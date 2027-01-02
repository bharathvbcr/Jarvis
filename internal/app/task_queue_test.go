package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestParseChecklist(t *testing.T) {
	t.Run("markdown checkboxes with checked skipped and subtasks folded", func(t *testing.T) {
		raw := `
- [x] Already finished task
  - checked subtask should also be skipped
- [ ] Open settings
  - enable dark mode
* [X] Also done
1. [ ] Check account balance
`
		got, err := ParseChecklist(raw)
		if err != nil {
			t.Fatalf("ParseChecklist: %v", err)
		}
		want := []string{
			"Open settings\n  - enable dark mode",
			"Check account balance",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	})

	t.Run("cjk and unicode lists", func(t *testing.T) {
		raw := `
一、检查账户余额
二、导出月度报表
① 确认通知已读
・关闭设置窗口
✅ 已完成项目
☐ 验证最终状态
`
		got, err := ParseChecklist(raw)
		if err != nil {
			t.Fatalf("ParseChecklist: %v", err)
		}
		want := []string{
			"检查账户余额",
			"导出月度报表",
			"确认通知已读",
			"关闭设置窗口",
			"验证最终状态",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	})

	t.Run("all checked rejected cleanly", func(t *testing.T) {
		_, err := ParseChecklist("- [x] First\n- [X] Second\n✅ Third\n")
		if err == nil || !strings.Contains(err.Error(), "all checklist items are already checked") {
			t.Fatalf("got %v, want all-checked error", err)
		}
	})

	t.Run("empty rejected cleanly", func(t *testing.T) {
		_, err := ParseChecklist("   \n\t\n")
		if err == nil || !strings.Contains(err.Error(), "no tasks") {
			t.Fatalf("got %v, want empty error", err)
		}
	})

	t.Run("over 20 items rejected", func(t *testing.T) {
		var b strings.Builder
		for i := 1; i <= MaxQueueItems+1; i++ {
			fmt.Fprintf(&b, "- [ ] Task %d\n", i)
		}
		_, err := ParseChecklist(b.String())
		if err == nil || !strings.Contains(err.Error(), "max 20") {
			t.Fatalf("got %v, want max 20 error", err)
		}
	})
}

func waitQueueDone(t *testing.T, a *App, queueID string) QueueView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		view, err := a.GetQueue(queueID)
		if err != nil {
			t.Fatalf("GetQueue(%s): %v", queueID, err)
		}
		if view.Status != "running" {
			return view
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("queue %s did not finish before deadline", queueID)
	return QueueView{}
}

func waitTaskDone(t *testing.T, a *App, taskID string) TaskView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		view, err := a.getTask(taskID)
		if err != nil {
			t.Fatalf("getTask(%s): %v", taskID, err)
		}
		if view.Status != "running" {
			return view
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task %s did not finish before deadline", taskID)
	return TaskView{}
}

func queueTestApp(t *testing.T) *App {
	t.Helper()
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestQueueStartSequentialAndBatchReport(t *testing.T) {
	a := queueTestApp(t)
	var mu sync.Mutex
	var executed []string
	a.routerDiscoveryHook = func(_ context.Context, req DiscoveryRequest) (RunView, error) {
		mu.Lock()
		executed = append(executed, req.Task)
		idx := len(executed)
		mu.Unlock()
		return RunView{RunID: fmt.Sprintf("run-%d", idx), Mode: req.Mode}, nil
	}

	started, err := a.StartQueue(QueueStartRequest{
		Tenant:    "north",
		Provider:  DiscoveryProviderFixture,
		Checklist: "- [x] Done already\n- [ ] Step one\n- [ ] Step two\n- [ ] Step three\n",
	})
	if err != nil {
		t.Fatalf("StartQueue: %v", err)
	}
	if started.QueueID == "" || started.Total != 3 || len(started.TaskIDs) != 3 {
		t.Fatalf("unexpected started view: %+v", started)
	}

	done := waitQueueDone(t, a, started.QueueID)
	if done.Status != "succeeded" || done.Succeeded != 3 || done.Failed != 0 || done.Cancelled != 0 {
		t.Fatalf("unexpected final queue: %+v", done)
	}
	if done.Report == nil || done.Report.Summary != "3/3 tasks succeeded" || done.Summary != "3/3 tasks succeeded" {
		t.Fatalf("unexpected report: %+v", done.Report)
	}
	if !slices.Equal(executed, []string{"Step one", "Step two", "Step three"}) {
		t.Fatalf("execution order = %#v, want sequential 1,2,3", executed)
	}

	// Child tasks are inspectable via jarvis.task.get and jarvis.task.list.
	child, err := a.getTask(started.TaskIDs[1])
	if err != nil || child.Status != "succeeded" || child.Result == nil || child.Result.RunID != "run-2" {
		t.Fatalf("getTask(child) = %+v, %v", child, err)
	}
	list, err := a.ListTasks(TaskListRequest{QueueID: started.QueueID})
	if err != nil || len(list.Tasks) != 3 || list.Done != 3 {
		t.Fatalf("ListTasks = %+v, %v", list, err)
	}
}

func TestQueueContinueOnErrorFalseAndTrue(t *testing.T) {
	t.Run("stop on first error by default", func(t *testing.T) {
		a := queueTestApp(t)
		var executed []string
		a.routerDiscoveryHook = func(_ context.Context, req DiscoveryRequest) (RunView, error) {
			executed = append(executed, req.Task)
			if req.Task == "Fail here" {
				return RunView{RunID: "run-fail"}, errors.New("boom")
			}
			return RunView{RunID: "run-ok"}, nil
		}
		started, err := a.StartQueue(QueueStartRequest{
			Tenant:   "north",
			Provider: DiscoveryProviderFixture,
			Items: []QueueItemRequest{
				{Task: "First"},
				{Task: "Fail here"},
				{Task: "Never runs"},
			},
		})
		if err != nil {
			t.Fatalf("StartQueue: %v", err)
		}
		done := waitQueueDone(t, a, started.QueueID)
		if done.Status != "failed" || done.Succeeded != 1 || done.Failed != 1 || done.Cancelled != 1 {
			t.Fatalf("unexpected view: %+v", done)
		}
		if done.Report == nil || done.Report.StoppedAt != 2 {
			t.Fatalf("unexpected report: %+v", done.Report)
		}
		if !slices.Equal(executed, []string{"First", "Fail here"}) {
			t.Fatalf("executed = %#v, want First then Fail here", executed)
		}
	})

	t.Run("continue_on_error executes remaining items", func(t *testing.T) {
		a := queueTestApp(t)
		var executed []string
		a.routerDiscoveryHook = func(_ context.Context, req DiscoveryRequest) (RunView, error) {
			executed = append(executed, req.Task)
			if req.Task == "Fail here" {
				return RunView{RunID: "run-fail"}, errors.New("boom")
			}
			return RunView{RunID: "run-ok"}, nil
		}
		started, err := a.StartQueue(QueueStartRequest{
			Tenant:          "north",
			Provider:        DiscoveryProviderFixture,
			ContinueOnError: true,
			Items: []QueueItemRequest{
				{Task: "First"},
				{Task: "Fail here"},
				{Task: "Third still runs"},
			},
		})
		if err != nil {
			t.Fatalf("StartQueue: %v", err)
		}
		done := waitQueueDone(t, a, started.QueueID)
		if done.Status != "failed" || done.Succeeded != 2 || done.Failed != 1 || done.Cancelled != 0 {
			t.Fatalf("unexpected view: %+v", done)
		}
		if done.Report == nil || done.Report.StoppedAt != 0 || done.Report.Summary != "2/3 tasks succeeded, 1 failed" {
			t.Fatalf("unexpected report: %+v", done.Report)
		}
		if !slices.Equal(executed, []string{"First", "Fail here", "Third still runs"}) {
			t.Fatalf("executed = %#v", executed)
		}
	})
}

func TestQueueCancel(t *testing.T) {
	a := queueTestApp(t)
	startedCh := make(chan struct{})
	a.routerDiscoveryHook = func(ctx context.Context, req DiscoveryRequest) (RunView, error) {
		close(startedCh)
		<-ctx.Done()
		return RunView{}, ctx.Err()
	}

	started, err := a.StartQueue(QueueStartRequest{
		Tenant:    "north",
		Provider:  DiscoveryProviderFixture,
		Checklist: "- [ ] Slow task\n- [ ] Second task\n",
	})
	if err != nil {
		t.Fatalf("StartQueue: %v", err)
	}
	<-startedCh

	if _, err := a.CancelQueue(started.QueueID); err != nil {
		t.Fatalf("CancelQueue: %v", err)
	}
	done := waitQueueDone(t, a, started.QueueID)
	if done.Status != "cancelled" || done.Cancelled != 2 || done.Succeeded != 0 {
		t.Fatalf("unexpected cancelled queue: %+v", done)
	}
}

func TestQueueMutualExclusionWithTaskAndDesktop(t *testing.T) {
	a := queueTestApp(t)

	// 1. Active desktop owner blocks StartQueue.
	a.mu.Lock()
	a.active = "session-active-1"
	a.mu.Unlock()
	if _, err := a.StartQueue(QueueStartRequest{
		Tenant:    "north",
		Provider:  DiscoveryProviderFixture,
		Checklist: "- [ ] Check balance",
	}); err == nil || !strings.Contains(err.Error(), "session-active-1") {
		t.Fatalf("expected busy desktop error, got %v", err)
	}
	a.mu.Lock()
	a.active = ""
	a.mu.Unlock()

	// 2. Running queue blocks StartTask and a second StartQueue.
	block := make(chan struct{})
	inHook := make(chan struct{})
	a.routerDiscoveryHook = func(ctx context.Context, _ DiscoveryRequest) (RunView, error) {
		select {
		case inHook <- struct{}{}:
		default:
		}
		select {
		case <-block:
			return RunView{RunID: "r1"}, nil
		case <-ctx.Done():
			return RunView{}, ctx.Err()
		}
	}
	q, err := a.StartQueue(QueueStartRequest{
		Tenant:    "north",
		Provider:  DiscoveryProviderFixture,
		Checklist: "- [ ] Hold lane",
	})
	if err != nil {
		t.Fatalf("StartQueue: %v", err)
	}
	<-inHook

	if got := a.ActiveCount(); got < 1 {
		t.Fatalf("ActiveCount = %d, want >= 1 while queue is running", got)
	}
	if _, err := a.StartTask(TaskRunRequest{Tenant: "north", Task: "Single", Provider: DiscoveryProviderFixture}); err == nil || !strings.Contains(err.Error(), q.QueueID) {
		t.Fatalf("StartTask while queue running = %v, want queue busy error", err)
	}
	if _, err := a.StartQueue(QueueStartRequest{Tenant: "north", Provider: DiscoveryProviderFixture, Checklist: "- [ ] Second"}); err == nil || !strings.Contains(err.Error(), q.QueueID) {
		t.Fatalf("second StartQueue while queue running = %v, want queue busy error", err)
	}
	close(block)
	waitQueueDone(t, a, q.QueueID)

	// 3. Running single task blocks StartQueue.
	block2 := make(chan struct{})
	inHook2 := make(chan struct{})
	a.routerDiscoveryHook = func(ctx context.Context, _ DiscoveryRequest) (RunView, error) {
		select {
		case inHook2 <- struct{}{}:
		default:
		}
		select {
		case <-block2:
			return RunView{RunID: "r2"}, nil
		case <-ctx.Done():
			return RunView{}, ctx.Err()
		}
	}
	single, err := a.StartTask(TaskRunRequest{Tenant: "north", Task: "Single", Provider: DiscoveryProviderFixture})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	<-inHook2
	if _, err := a.StartQueue(QueueStartRequest{Tenant: "north", Provider: DiscoveryProviderFixture, Checklist: "- [ ] Blocked"}); err == nil || !strings.Contains(err.Error(), single.TaskID) {
		t.Fatalf("StartQueue while task running = %v, want task busy error", err)
	}
	close(block2)
	waitTaskDone(t, a, single.TaskID)
}

func TestQueueRetainedSeparatelyFromSingleTaskRingBuffer(t *testing.T) {
	a := queueTestApp(t)
	a.routerDiscoveryHook = func(_ context.Context, _ DiscoveryRequest) (RunView, error) {
		return RunView{RunID: "r-ok"}, nil
	}

	q, err := a.StartQueue(QueueStartRequest{
		Tenant:    "north",
		Provider:  DiscoveryProviderFixture,
		Checklist: "- [ ] Batch item 1\n- [ ] Batch item 2\n",
	})
	if err != nil {
		t.Fatalf("StartQueue: %v", err)
	}
	waitQueueDone(t, a, q.QueueID)

	// Run more than maxRetainedTasks (16) single tasks to roll over the single-task ring buffer.
	for i := range maxRetainedTasks + 4 {
		tv, err := a.StartTask(TaskRunRequest{
			Tenant:   "north",
			Task:     fmt.Sprintf("Single %d", i),
			Provider: DiscoveryProviderFixture,
		})
		if err != nil {
			t.Fatalf("StartTask %d: %v", i, err)
		}
		waitTaskDone(t, a, tv.TaskID)
	}

	// The batch queue and all of its items must still be inspectable.
	got, err := a.GetQueue(q.QueueID)
	if err != nil {
		t.Fatalf("GetQueue after ring buffer rollover: %v", err)
	}
	if got.Status != "succeeded" || len(got.Items) != 2 {
		t.Fatalf("unexpected retained queue: %+v", got)
	}
	list, err := a.ListTasks(TaskListRequest{})
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(list.Tasks) != maxRetainedTasks+2 {
		t.Fatalf("ListTasks len = %d, want %d (16 single + 2 queue items)", len(list.Tasks), maxRetainedTasks+2)
	}
}

func TestQueueStructuredItemsMergeInputsAndFilters(t *testing.T) {
	a := queueTestApp(t)
	var seenInputs []map[string]workflow.Value
	a.routerDiscoveryHook = func(_ context.Context, req DiscoveryRequest) (RunView, error) {
		seenInputs = append(seenInputs, req.Inputs)
		return RunView{RunID: "r-inputs"}, nil
	}

	q, err := a.StartQueue(QueueStartRequest{
		Tenant:   "north",
		Provider: DiscoveryProviderFixture,
		Inputs: map[string]workflow.Value{
			"shared": {Type: "string", Text: "base"},
			"slot":   {Type: "string", Text: "default"},
		},
		Items: []QueueItemRequest{
			{Task: "Item 1"},
			{Task: "Item 2", Inputs: map[string]workflow.Value{"slot": {Type: "string", Text: "override"}}},
		},
	})
	if err != nil {
		t.Fatalf("StartQueue: %v", err)
	}
	waitQueueDone(t, a, q.QueueID)
	if len(seenInputs) != 2 {
		t.Fatalf("got %d runs, want 2", len(seenInputs))
	}
	if seenInputs[0]["shared"].Text != "base" || seenInputs[0]["slot"].Text != "default" {
		t.Fatalf("item 0 inputs = %+v", seenInputs[0])
	}
	if seenInputs[1]["shared"].Text != "base" || seenInputs[1]["slot"].Text != "override" {
		t.Fatalf("item 1 inputs = %+v", seenInputs[1])
	}

	// Verify status filter validation.
	if _, err := a.ListTasks(TaskListRequest{Status: "bogus"}); err == nil {
		t.Fatal("expected error for invalid status filter")
	}
	filtered, err := a.ListTasks(TaskListRequest{Status: "succeeded", QueueID: q.QueueID})
	if err != nil || len(filtered.Tasks) != 2 || filtered.Done != 2 {
		t.Fatalf("filtered ListTasks = %+v, %v", filtered, err)
	}
}
