package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
)

const maxWorkerSchedules = 64

type workerScheduleEntry struct {
	workerID, instance, originTask, mode string
	id, lastTask, issue, originGoal      string
	dispatching, paused                  bool
}

// workerSchedules is owned by the conversation, not the worker process. It
// deliberately does not persist: closing the controller cancels every timer.
type workerSchedules struct {
	owner  *swarmController
	mu     sync.Mutex
	stores map[string]*agenttool.Schedule
	items  map[string]*workerScheduleEntry
	events chan string
	done   chan struct{}
}

func (s *workerSchedules) protects(workerID string) bool {
	if s == nil || workerID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.items {
		if entry != nil && entry.workerID == workerID {
			return true
		}
	}
	return false
}

func scheduleKey(worker, id string) string { return worker + "\x00" + id }

func newWorkerSchedules(c *swarmController) *workerSchedules {
	s := &workerSchedules{owner: c, stores: make(map[string]*agenttool.Schedule), items: make(map[string]*workerScheduleEntry), events: make(chan string, 64), done: make(chan struct{})}
	go s.loop()
	return s
}

func (s *workerSchedules) loop() {
	defer close(s.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.owner.ctx.Done():
			return
		case now := <-ticker.C:
			s.dispatchDue(now)
		}
	}
}

// handleWorkerSchedule runs on the authenticated worker control channel.
// The worker cannot name another task, another instance, or a broader mode.
func (c *swarmController) handleWorkerSchedule(ctx context.Context, worker manager.Worker, req manager.ScheduleRequest) (json.RawMessage, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, errors.New("swarm: session closed")
	}
	if len(req.Args) > 8192 || req.WorkerInstance != worker.WorkerInstance {
		return nil, errors.New("swarm: invalid schedule request")
	}
	task, ok := c.core.Task(req.TaskID)
	if !ok || task.Assignee != worker.ID || task.Attempt != req.Attempt || task.WorkerInstance != worker.WorkerInstance ||
		(task.Status != manager.TaskRunning && task.Status != manager.TaskDispatching) {
		return nil, errors.New("swarm: schedule request does not match an active task")
	}
	if err := c.checkWorkerBinding(worker.ID, worker.WorkerInstance); err != nil {
		return nil, err
	}
	result, err := c.schedules.call(ctx, worker, task, req.Action, req.Args)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (s *workerSchedules) call(ctx context.Context, worker manager.Worker, task manager.Task, action string, args json.RawMessage) (agentcore.AgentToolResult, error) {
	if action != "schedule_create" && action != "schedule_list" && action != "schedule_delete" {
		return agentcore.AgentToolResult{}, errors.New("swarm: unsupported schedule operation")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner.ctx.Err() != nil {
		return agentcore.AgentToolResult{}, errors.New("swarm: session closed")
	}
	store := s.stores[worker.ID]
	if store == nil {
		store = agenttool.NewSchedule()
		s.stores[worker.ID] = store
	}
	if action == "schedule_list" {
		var text strings.Builder
		for _, reminder := range store.List() {
			entry := s.items[scheduleKey(worker.ID, reminder.ID)]
			if entry == nil {
				continue
			}
			state := reminder.Status(time.Now())
			if entry.dispatching {
				state = "dispatching"
			} else if entry.paused {
				state = "attention"
			}
			fmt.Fprintf(&text, "%s  %s  next %s  last task %s  prompt: %s", reminder.ID, state, reminder.NextFire().Format(time.RFC3339), entry.lastTask, reminder.Prompt)
			if entry.issue != "" {
				fmt.Fprintf(&text, "  issue: %s", entry.issue)
			}
			text.WriteByte('\n')
		}
		if text.Len() == 0 {
			text.WriteString("no worker schedules")
		}
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text.String())}}, nil
	}
	if action == "schedule_create" {
		var create struct{ Prompt string }
		if json.Unmarshal(args, &create) != nil || len(create.Prompt) > 3000 || len(s.items) >= maxWorkerSchedules {
			return agentcore.AgentToolResult{}, errors.New("swarm: schedule prompt is too long or schedule limit reached")
		}
	}
	if action == "schedule_delete" {
		var del struct{ ID string }
		if json.Unmarshal(args, &del) != nil {
			return agentcore.AgentToolResult{}, errors.New("swarm: invalid schedule id")
		}
		entry := s.items[scheduleKey(worker.ID, del.ID)]
		if entry == nil || entry.dispatching {
			return agentcore.AgentToolResult{}, errors.New("swarm: schedule missing or dispatch already in progress")
		}
	}
	before := len(store.List())
	for _, tool := range agenttool.ScheduleTools(store) {
		if tool.Name() != action {
			continue
		}
		result, err := tool.Execute(ctx, "", args, nil)
		if err != nil || result.IsError {
			return result, err
		}
		switch action {
		case "schedule_create":
			items := store.List()
			if len(items) != before+1 {
				return agentcore.AgentToolResult{}, errors.New("swarm: schedule creation outcome unknown")
			}
			item := items[len(items)-1]
			mode := task.WriteScope.Mode
			if mode == "" {
				mode = "read"
			}
			s.items[scheduleKey(worker.ID, item.ID)] = &workerScheduleEntry{workerID: worker.ID, instance: worker.WorkerInstance, originTask: task.ID, originGoal: scheduleOrigin(task.Goal), mode: mode, id: item.ID}
		case "schedule_delete":
			var del struct{ ID string }
			_ = json.Unmarshal(args, &del)
			delete(s.items, scheduleKey(worker.ID, del.ID))
		}
		return result, nil
	}
	return agentcore.AgentToolResult{}, errors.New("swarm: schedule tool unavailable")
}

func (s *workerSchedules) delete(worker, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := scheduleKey(worker, id)
	entry := s.items[key]
	if entry == nil || entry.dispatching || s.stores[worker] == nil || !s.stores[worker].Delete(id) {
		return false
	}
	delete(s.items, key)
	return true
}

func (s *workerSchedules) snapshot(worker string) []manager.WorkerScheduleView {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []manager.WorkerScheduleView
	for id, store := range s.stores {
		if worker != "" && id != worker {
			continue
		}
		for _, reminder := range store.List() {
			entry := s.items[scheduleKey(id, reminder.ID)]
			if entry == nil {
				continue
			}
			state := reminder.Status(time.Now())
			if entry.dispatching {
				state = "dispatching"
			} else if entry.paused {
				state = "attention"
			}
			out = append(out, manager.WorkerScheduleView{WorkerID: id, ID: reminder.ID, Prompt: reminder.Prompt, Mode: entry.mode, State: state, OriginTask: entry.originTask, LastTaskID: entry.lastTask, Error: entry.issue, NextFire: reminder.NextFire()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].WorkerID != out[j].WorkerID {
			return out[i].WorkerID < out[j].WorkerID
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// A new task has a fresh transcript. Carry a bounded, terminal-safe description
// of its origin, without overflowing the manager's 4096-byte goal limit.
func scheduleOrigin(goal string) string {
	goal = manager.Brief(goal, 4096)
	if len(goal) <= 600 {
		return goal
	}
	n := 600
	for n > 0 && !utf8.ValidString(goal[:n]) {
		n--
	}
	return goal[:n] + "…"
}

func (c *swarmController) scheduleView() manager.WorkspaceView {
	view := c.core.View(time.Now())
	view.Board = c.core.BoardTail(c.boardHistoryLimit())
	for i := range view.Board {
		view.Board[i].Text = manager.TruncateUTF8(view.Board[i].Text, 6000)
	}
	view.Plan, view.PlanStatus, view.LivePlan = c.core.PlanOverview()
	view.BoardLastSeq = c.core.BoardLastSeq()
	view.BoardNeedsYou = len(c.core.BoardUnread("you"))
	c.attachSchedules(&view)
	return view
}

func (c *swarmController) boardHistoryLimit() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.boardLimit <= 0 {
		return 120
	}
	return c.boardLimit
}

func (c *swarmController) moreBoardHistory() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.boardLimit <= 0 {
		c.boardLimit = 120
	}
	next := c.boardLimit * 2
	if next > manager.BoardPostLimit {
		next = manager.BoardPostLimit
	}
	if next > c.boardLimit {
		c.boardLimit = next
	}
	return c.boardLimit
}

func (c *swarmController) attachSchedules(view *manager.WorkspaceView) {
	for _, item := range c.schedules.snapshot("") {
		for i := range view.Workers {
			if view.Workers[i].ID == item.WorkerID {
				view.Workers[i].Schedules = append(view.Workers[i].Schedules, item)
				break
			}
		}
	}
}

// statusView is the model-facing lightweight snapshot. Board history and full
// task details are fetched explicitly through board_read/wait.
func (c *swarmController) statusView() manager.WorkspaceView {
	view := c.core.View(time.Now())
	view.Plan, view.PlanStatus, view.LivePlan = c.core.PlanOverview()
	view.BoardLastSeq = c.core.BoardLastSeq()
	view.BoardNeedsYou = len(c.core.BoardUnread("you"))
	c.attachSchedules(&view)
	return view
}

func (s *workerSchedules) alert(entry *workerScheduleEntry, message string) {
	entry.paused, entry.issue = true, manager.Brief(message, 200)
	select {
	case s.events <- fmt.Sprintf("Worker schedule %s for %s needs attention: %s", entry.id, entry.workerID, entry.issue):
	default:
	}
}

// dispatchDue waits for the prior task's review and other active work to
// settle. A call with an unknown outcome is never retried automatically.
func (s *workerSchedules) dispatchDue(now time.Time) {
	s.mu.Lock()
	var chosen *workerScheduleEntry
	var prompt string
	for key, entry := range s.items {
		if entry.paused || entry.dispatching {
			continue
		}
		for _, reminder := range s.stores[entry.workerID].List() {
			if scheduleKey(entry.workerID, reminder.ID) != key || reminder.NextFire().IsZero() || reminder.NextFire().After(now) {
				continue
			}
			origin, exists := s.owner.core.Task(entry.originTask)
			if !exists || origin.Status == manager.TaskFailed || origin.Status == manager.TaskDismissed {
				s.alert(entry, "originating task is unavailable or rejected; inspect before rescheduling")
				continue
			}
			if origin.Status != manager.TaskDone {
				continue
			}
			worker, ok := s.owner.core.WorkersByID(entry.workerID)
			if !ok || worker.WorkerInstance != entry.instance || worker.Status == manager.WorkerStopped || worker.Status == manager.WorkerUnknown || worker.Status == manager.WorkerFailed {
				s.alert(entry, "worker unavailable or replaced; inspect before rescheduling")
				continue
			}
			if !worker.Dispatchable() || s.workerBusy(entry.workerID) {
				continue
			}
			entry.dispatching = true
			chosen, prompt = entry, reminder.Prompt
			break
		}
		if chosen != nil {
			break
		}
	}
	s.mu.Unlock()
	if chosen == nil || s.owner.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.owner.ctx, 20*time.Second)
	defer cancel()
	var task manager.Task
	issue := "worker identity or owner policy changed; inspect before retrying"
	err := s.owner.checkWorkerBinding(chosen.workerID, chosen.instance)
	if err == nil {
		s.owner.mu.Lock()
		mode, state := s.owner.launch.Permissions, s.owner.perms
		s.owner.mu.Unlock()
		if state != nil {
			mode = state.Mode().String()
		}
		resolved, ok := permissions.Parse(mode)
		if !ok || resolved == permissions.Ask || resolved == permissions.ReadOnly {
			err = errors.New("scheduled dispatch requires operator authorization in the current mode")
			issue = "scheduled dispatch requires operator authorization in the current mode"
		}
	}
	if err == nil {
		s.mu.Lock()
		reserved := s.stores[chosen.workerID].MarkDue(chosen.id, now)
		s.mu.Unlock()
		if !reserved {
			err = errors.New("schedule is no longer due")
			issue = "schedule is no longer due; inspect before retrying"
		}
	}
	if err == nil {
		issue = "dispatch failed or outcome is unknown; inspect before retrying"
		goal := fmt.Sprintf("[Swarm scheduled task %s; originating task %s]\nOriginal task: %s\nFollow-up: %s", chosen.id, chosen.originTask, chosen.originGoal, strings.TrimSpace(prompt))
		var boardWorker manager.Worker
		workspaceNote := ""
		if worker, ok := s.owner.core.WorkersByID(chosen.workerID); ok {
			boardWorker = worker
			workspaceNote = manager.WorkerWorkspaceNote(worker)
		}
		req := manager.CreateTaskRequest{Goal: goal, Mode: chosen.mode, WorkspaceNote: workspaceNote}
		if chosen.mode == "write" {
			req.Repo = s.owner.project
			if boardWorker.Project != "" {
				req.Repo = boardWorker.Project
			}
		}
		task, err = s.owner.core.CreateTask(ctx, req)
		if err == nil {
			_, err = s.owner.core.AssignTaskInstance(ctx, task.ID, chosen.workerID, chosen.instance)
		}
	}
	taskID := task.ID
	s.mu.Lock()
	defer s.mu.Unlock()
	chosen.dispatching = false
	chosen.lastTask = taskID
	if err != nil && s.owner.ctx.Err() == nil {
		s.alert(chosen, issue)
	}
}

func (s *workerSchedules) workerBusy(workerID string) bool {
	for _, task := range s.owner.core.Tasks() {
		if task.Assignee != workerID || task.Attempt == 0 {
			continue
		}
		switch task.Status {
		case manager.TaskQueued, manager.TaskDispatching, manager.TaskRunning, manager.TaskBlocked, manager.TaskReview, manager.TaskChangesRequested:
			return true
		}
	}
	return false
}
