package tui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
)

func scheduledWorker(t *testing.T, mode string) (*swarmController, manager.Worker, manager.Task) {
	t.Helper()
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	raw, _ := json.Marshal(map[string]string{"action": "spawn", "name": "worker", "goal": "inspect", "mode": mode})
	if _, err := c.CallSwarm(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	task := c.core.Tasks()[0]
	worker, ok := c.core.WorkersByID(task.Assignee)
	if !ok {
		t.Fatal("worker not found")
	}
	return c, worker, task
}

func createWorkerSchedule(t *testing.T, c *swarmController, w manager.Worker, task manager.Task, at time.Time) {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"prompt": "check again", "at": at.UTC().Format(time.RFC3339)})
	req := manager.ScheduleRequest{Subscription: manager.Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}, Action: "schedule_create", Args: args}
	if _, err := c.handleWorkerSchedule(t.Context(), w, req); err != nil {
		t.Fatal(err)
	}
}

func finishScheduledOrigin(t *testing.T, c *swarmController, task manager.Task) {
	t.Helper()
	if _, err := c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	if _, err := c.core.ReviewTask(t.Context(), task.ID, manager.ReviewRequest{Verdict: "approve", Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerScheduleWaitsForReviewAndDispatchesNewTask(t *testing.T) {
	for _, mode := range []string{"read", "write"} {
		t.Run(mode, func(t *testing.T) {
			c, w, task := scheduledWorker(t, mode)
			at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
			createWorkerSchedule(t, c, w, task, at)
			c.schedules.dispatchDue(at)
			if got := len(c.core.Tasks()); got != 1 {
				t.Fatalf("busy worker dispatched a new task: %d", got)
			}
			if _, err := c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance); err != nil {
				t.Fatal(err)
			}
			c.schedules.dispatchDue(at)
			if got := len(c.core.Tasks()); got != 1 {
				t.Fatalf("pending review dispatched a new task: %d", got)
			}
			if _, err := c.core.ReviewTask(t.Context(), task.ID, manager.ReviewRequest{Verdict: "approve", Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}); err != nil {
				t.Fatal(err)
			}
			c.schedules.dispatchDue(at)
			items := c.schedules.snapshot(w.ID)
			if len(items) != 1 || items[0].State != "delivered" || items[0].LastTaskID == "" {
				t.Fatalf("schedule after dispatch = %+v", items)
			}
			newTask, ok := c.core.Task(items[0].LastTaskID)
			if !ok || newTask.Status != manager.TaskRunning || newTask.Assignee != w.ID || newTask.WriteScope.Mode != mode || !strings.Contains(newTask.Goal, "check again") || !strings.Contains(newTask.Goal, "Original task: inspect") {
				t.Fatalf("scheduled task = %+v", newTask)
			}
			if mode == "write" && newTask.WriteScope.LeaseID == "" {
				t.Fatal("scheduled write did not acquire a fresh lease")
			}
			c.schedules.dispatchDue(at.Add(time.Hour))
			if got := len(c.core.Tasks()); got != 2 {
				t.Fatalf("one-shot dispatched twice: %d", got)
			}
		})
	}
}

func TestWorkerScheduleIsFencedAndCanBeCancelled(t *testing.T) {
	c, w, task := scheduledWorker(t, "read")
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	createWorkerSchedule(t, c, w, task, at)
	args := json.RawMessage(`{"prompt":"bad","every_seconds":300}`)
	for _, sub := range []manager.Subscription{
		{TaskID: task.ID, Attempt: task.Attempt + 1, WorkerInstance: task.WorkerInstance},
		{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: "other"},
		{TaskID: "other", Attempt: task.Attempt, WorkerInstance: task.WorkerInstance},
	} {
		if _, err := c.handleWorkerSchedule(t.Context(), w, manager.ScheduleRequest{Subscription: sub, Action: "schedule_create", Args: args}); err == nil {
			t.Fatalf("accepted mismatched subscription %+v", sub)
		}
	}
	list, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"schedule_list"}`))
	if err != nil || len(list.([]manager.WorkerScheduleView)) != 1 {
		t.Fatalf("schedule_list = %+v, %v", list, err)
	}
	raw, _ := json.Marshal(map[string]string{"action": "schedule_delete", "workerId": w.ID, "scheduleId": "sched-1"})
	if _, err := c.CallSwarm(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	finishScheduledOrigin(t, c, task)
	c.schedules.dispatchDue(at)
	if got := len(c.core.Tasks()); got != 1 {
		t.Fatalf("cancelled schedule dispatched: %d", got)
	}
}

func TestWorkerScheduleDoesNotDispatchAfterPermissionChange(t *testing.T) {
	c, w, task := scheduledWorker(t, "read")
	c.mu.Lock()
	c.perms = permissions.New(permissions.Auto)
	c.mu.Unlock()
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	createWorkerSchedule(t, c, w, task, at)
	finishScheduledOrigin(t, c, task)
	c.perms.Set(permissions.Ask)
	c.schedules.dispatchDue(at)
	items := c.schedules.snapshot(w.ID)
	if len(items) != 1 || items[0].State != "attention" || len(c.core.Tasks()) != 1 {
		t.Fatalf("changed policy did not pause schedule: %+v", items)
	}
	select {
	case <-c.schedules.events:
	default:
		t.Fatal("coordinator was not notified")
	}
}

func TestWorkerScheduleAskModeDoesNotBypassAssignmentConfirmation(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "ask", Sandbox: "auto"}, nil)
	c.mu.Lock()
	c.perms = permissions.New(permissions.Ask)
	c.mu.Unlock()
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"inspect","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	task := c.core.Tasks()[0]
	w, _ := c.core.WorkersByID(task.Assignee)
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	createWorkerSchedule(t, c, w, task, at)
	finishScheduledOrigin(t, c, task)
	c.schedules.dispatchDue(at)
	items := c.schedules.snapshot(w.ID)
	if len(items) != 1 || items[0].State != "attention" || !strings.Contains(items[0].Error, "operator authorization") || items[0].NextFire.IsZero() || len(c.core.Tasks()) != 1 {
		t.Fatalf("ask-mode dispatch was not held for authorization: %+v", items)
	}
}

func TestWorkerScheduleEndsWithConversation(t *testing.T) {
	c, w, task := scheduledWorker(t, "read")
	createWorkerSchedule(t, c, w, task, time.Now().Add(time.Hour))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.schedules.done:
	case <-time.After(time.Second):
		t.Fatal("schedule loop survived controller shutdown")
	}
	_, err := c.handleWorkerSchedule(context.Background(), w, manager.ScheduleRequest{})
	if err == nil {
		t.Fatal("closed conversation accepted a schedule request")
	}
}

type uncertainScheduleBackend struct {
	*swarmTestBackend
	assignments int
}

func (b *uncertainScheduleBackend) Send(ctx context.Context, w manager.Worker, method string, raw json.RawMessage) error {
	if method == "task.assign" {
		b.assignments++
		if b.assignments > 1 {
			return errors.New("connection lost after dispatch")
		}
	}
	return b.swarmTestBackend.Send(ctx, w, method, raw)
}

func TestWorkerScheduleUnknownDispatchIsNeverRetried(t *testing.T) {
	backend := &uncertainScheduleBackend{swarmTestBackend: &swarmTestBackend{}}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"inspect","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	origin := c.core.Tasks()[0]
	w, _ := c.core.WorkersByID(origin.Assignee)
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	createWorkerSchedule(t, c, w, origin, at)
	finishScheduledOrigin(t, c, origin)
	c.schedules.dispatchDue(at)
	items := c.schedules.snapshot(w.ID)
	if len(items) != 1 || items[0].State != "attention" || items[0].LastTaskID == "" {
		t.Fatalf("uncertain dispatch not exposed: %+v", items)
	}
	unknown, ok := c.core.Task(items[0].LastTaskID)
	if !ok || unknown.BlockedReason != "dispatch_unknown" {
		t.Fatalf("missing uncertain task: %+v", unknown)
	}
	c.schedules.dispatchDue(at.Add(24 * time.Hour))
	if backend.assignments != 2 {
		t.Fatalf("retried unknown dispatch: %d assignments", backend.assignments)
	}
}

func TestWorkerScheduleDoesNotRunAfterRejectedOrigin(t *testing.T) {
	c, w, task := scheduledWorker(t, "read")
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	createWorkerSchedule(t, c, w, task, at)
	if _, err := c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	if _, err := c.core.ReviewTask(t.Context(), task.ID, manager.ReviewRequest{Verdict: "reject"}); err != nil {
		t.Fatal(err)
	}
	c.schedules.dispatchDue(at)
	items := c.schedules.snapshot(w.ID)
	if len(items) != 1 || items[0].State != "attention" || len(c.core.Tasks()) != 1 {
		t.Fatalf("rejected task still scheduled work: %+v", items)
	}
}

func TestWorkerSchedulesAreIsolatedBetweenWorkers(t *testing.T) {
	c, first, task := scheduledWorker(t, "read")
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"other","goal":"inspect separately","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	var secondTask manager.Task
	for _, candidate := range c.core.Tasks() {
		if candidate.Assignee != first.ID {
			secondTask = candidate
		}
	}
	second, ok := c.core.WorkersByID(secondTask.Assignee)
	if !ok {
		t.Fatal("second worker not found")
	}
	at := time.Now().Add(time.Hour)
	createWorkerSchedule(t, c, first, task, at)
	createWorkerSchedule(t, c, second, secondTask, at)
	if a, b := c.schedules.snapshot(first.ID), c.schedules.snapshot(second.ID); len(a) != 1 || len(b) != 1 || a[0].ID != "sched-1" || b[0].ID != "sched-1" {
		t.Fatalf("not independently scoped: %+v / %+v", a, b)
	}
	if !c.schedules.delete(first.ID, "sched-1") || len(c.schedules.snapshot(second.ID)) != 1 {
		t.Fatal("deleting one worker's schedule affected another")
	}
	view := c.scheduleView()
	for _, row := range view.Workers {
		if row.ID == second.ID && len(row.Schedules) != 1 {
			t.Fatal("worker schedule is absent from the tree projection")
		}
	}
}

func TestWorkerScheduleTimerDispatchesWhenIdle(t *testing.T) {
	c, w, task := scheduledWorker(t, "read")
	createWorkerSchedule(t, c, w, task, time.Now().Add(2*time.Second))
	finishScheduledOrigin(t, c, task)
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatalf("schedule did not dispatch: %+v", c.schedules.snapshot(w.ID))
		case <-tick.C:
			if items := c.schedules.snapshot(w.ID); len(items) == 1 && items[0].LastTaskID != "" {
				if task, ok := c.core.Task(items[0].LastTaskID); !ok || task.Status != manager.TaskRunning {
					t.Fatalf("timer task = %+v, present=%t", task, ok)
				}
				return
			}
		}
	}
}

func TestWorkerSchedulePeriodicCoalescesWhileBusy(t *testing.T) {
	c, w, origin := scheduledWorker(t, "read")
	req := manager.ScheduleRequest{
		Subscription: manager.Subscription{TaskID: origin.ID, Attempt: origin.Attempt, WorkerInstance: origin.WorkerInstance},
		Action:       "schedule_create",
		Args:         json.RawMessage(`{"prompt":"check again","every_seconds":300}`),
	}
	if _, err := c.handleWorkerSchedule(t.Context(), w, req); err != nil {
		t.Fatal(err)
	}
	reminders := c.schedules.stores[w.ID].List()
	if len(reminders) != 1 {
		t.Fatal("periodic reminder missing")
	}
	firstDue := reminders[0].NextFire()
	finishScheduledOrigin(t, c, origin)
	c.schedules.dispatchDue(firstDue)
	items := c.schedules.snapshot(w.ID)
	if len(items) != 1 || items[0].LastTaskID == "" {
		t.Fatalf("first dispatch missing: %+v", items)
	}
	first, ok := c.core.Task(items[0].LastTaskID)
	if !ok {
		t.Fatal("first scheduled task missing")
	}
	// Several elapsed intervals while the first task runs must not stack up.
	later := firstDue.Add(20 * time.Minute)
	c.schedules.dispatchDue(later)
	if got := len(c.core.Tasks()); got != 2 {
		t.Fatalf("periodic schedule overlapped: %d tasks", got)
	}
	finishScheduledOrigin(t, c, first)
	c.schedules.dispatchDue(later)
	if got := len(c.core.Tasks()); got != 3 {
		t.Fatalf("missed periods were not coalesced into one run: %d tasks", got)
	}
}

func TestWorkerScheduleTreeSelectAndCancel(t *testing.T) {
	c, w, task := scheduledWorker(t, "read")
	createWorkerSchedule(t, c, w, task, time.Now().Add(time.Hour))
	createWorkerSchedule(t, c, w, task, time.Now().Add(2*time.Hour))
	m := NewModel(Options{})
	m.width, m.height = 120, 30
	m.session = &runSession{swarm: c}
	m.swarm = swarmPanel{open: true, selected: w.ID, view: c.scheduleView()}
	if got := ansi.Strip(m.swarmView()); !strings.Contains(got, "sched-1") || !strings.Contains(got, "d cancel") {
		t.Fatalf("schedule not displayed: %s", got)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: ']'})
	if got := ansi.Strip(m.swarmView()); !strings.Contains(got, "sched-2") {
		t.Fatalf("schedule selection did not move: %s", got)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'd'})
	if m.swarm.cancelSchedule == nil || !strings.Contains(ansi.Strip(m.swarmView()), "sched-2") {
		t.Fatal("cancel confirmation missing")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'y'})
	items := c.schedules.snapshot(w.ID)
	if len(items) != 1 || items[0].ID != "sched-1" {
		t.Fatalf("cancel removed the wrong schedule: %+v", items)
	}
}
