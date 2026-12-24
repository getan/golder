package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/swarmlease"
)

// swarmPanel is a session view, not a second conversation or manager mode.
type swarmPanel struct {
	open, opening  bool
	view           manager.WorkspaceView
	selected       string
	lastScan       time.Time
	issue          string
	confirmation   *swarmReviewConfirmation
	reviewing      bool
	pending        map[string]manager.Event
	notified       map[string]bool
	scheduleID     string
	cancelSchedule *swarmScheduleTarget
}

type swarmScheduleTarget struct{ workerID, scheduleID string }

type swarmReviewConfirmation struct {
	taskID, instance, verdict string
	attempt                   int
	updatedAt                 time.Time
	worker, goal, evidence    string
	files, tests              string
}

type swarmOpenedMsg struct {
	sessionID  string
	controller *swarmController
	lifetime   context.Context
	err        error
}

type swarmRefreshMsg struct {
	controller *swarmController
	view       manager.WorkspaceView
	scanned    bool
	err        error
}

type swarmReviewedMsg struct {
	controller *swarmController
	taskID     string
	err        error
}

func (m Model) openSwarm() (tea.Model, tea.Cmd) {
	m.input.Clear()
	m.menu.close()
	if m.session == nil {
		m.transcript.addSystem("Swarm is unavailable without an interactive session.")
		return m, nil
	}
	if m.session.swarm != nil {
		m.clearSelection()
		m.swarm.open = true
		return m, nil
	}
	if m.running {
		m.transcript.addSystem("Open /swarm after the current turn settles.")
		return m, nil
	}
	if m.swarm.opening {
		return m, nil
	}
	if m.opts.NewSwarmBackend == nil || m.session.reg == nil {
		m.transcript.addSystem("Swarm is unavailable in this session.")
		return m, nil
	}
	if _, ok := m.session.reg.Get("swarm"); !ok {
		m.transcript.addSystem("Swarm is disabled by the current tool policy.")
		return m, nil
	}
	if m.session.swarmOwner == nil {
		owner, err := swarmlease.New(golderhome.File("swarm/owners"))
		if err != nil {
			m.transcript.addSystem("Swarm could not establish its owner lifetime: " + manager.Brief(err.Error(), 180))
			return m, nil
		}
		m.session.swarmOwner = owner
	}
	m.swarm.opening = true
	lifetime, cancel := context.WithCancel(context.Background())
	m.session.swarmLifeCancel = cancel
	id, project, version, factory := m.session.header.ID, m.session.cwd, m.opts.Version, m.opts.NewSwarmBackend
	owner := m.session.swarmOwner
	return m, func() tea.Msg {
		backend := factory(version)
		if owned, ok := backend.(interface {
			SetSwarmOwner(*swarmlease.Lease, string)
		}); ok {
			owned.SetSwarmOwner(owner, id)
		}
		controller, err := newSwarmController(id, project, backend)
		if controller != nil {
			context.AfterFunc(lifetime, func() { _ = controller.Close() })
		}
		return swarmOpenedMsg{sessionID: id, controller: controller, lifetime: lifetime, err: err}
	}
}

func (m Model) finishSwarmOpen(msg swarmOpenedMsg) (tea.Model, tea.Cmd) {
	m.swarm.opening = false
	if m.session == nil || m.session.header.ID != msg.sessionID || msg.lifetime == nil || msg.lifetime.Err() != nil {
		if msg.controller != nil {
			_ = msg.controller.Close()
		}
		return m, nil
	}
	if msg.err != nil {
		m.session.closeSwarm()
		m.transcript.addSystem("Swarm could not start: " + manager.Brief(msg.err.Error(), 180))
		return m, nil
	}
	if m.running || m.resume.pending {
		m.session.closeSwarm()
		_ = msg.controller.Close()
		m.transcript.addSystem("The session changed while Swarm was starting; open /swarm again after it settles.")
		return m, nil
	}
	if err := m.session.attachSwarm(msg.controller); err != nil {
		m.session.closeSwarm()
		_ = msg.controller.Close()
		m.transcript.addSystem("Swarm could not start: " + manager.Brief(err.Error(), 180))
		return m, nil
	}
	m.swarm = swarmPanel{}
	m.transcript.addSystem("Swarm enabled: delegated work uses workers, including read-only work. The coordinator reviews worker results itself; F7 inspects workers. Use /swarm off for subagents; workers keep running.")
	m.relayout()
	return m, refreshSwarm(msg.controller, true, false)
}

// Switching routing never closes the controller or stops existing workers.
// Changing it while a run is active would mutate its advertised tool catalog.
func (m Model) setSwarmMode(enabled bool) (tea.Model, tea.Cmd) {
	m.input.Clear()
	m.menu.close()
	if m.session == nil || m.session.swarm == nil {
		m.transcript.addSystem("Open /swarm before switching its delegation mode.")
		return m, nil
	}
	if m.running {
		m.transcript.addSystem("Switch Swarm delegation mode after the current turn settles.")
		return m, nil
	}
	m.session.swarmMode = enabled
	if !enabled && m.session.agentCtx != nil && m.session.reg != nil {
		m.session.agentCtx.SystemPrompt = strings.TrimSuffix(m.session.agentCtx.SystemPrompt, swarmRoutingGuide)
		m.session.agentCtx.Tools = m.session.reg.List()
	}
	if enabled {
		m.transcript.addSystem("Swarm delegation mode on: delegated work uses workers, including read-only work.")
	} else {
		m.transcript.addSystem("Swarm delegation mode off: task subagents are available; existing workers continue running and remain visible with F7.")
	}
	m.relayout()
	return m, nil
}

func refreshSwarm(c *swarmController, scan, delay bool) tea.Cmd {
	return func() tea.Msg {
		if delay {
			timer := time.NewTimer(time.Second)
			defer timer.Stop()
			select {
			case <-c.ctx.Done():
				return nil
			case <-timer.C:
			}
		}
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		defer cancel()
		var first error
		if scan {
			first = c.core.SyncRegistry(ctx)
		}
		if _, err := c.core.SyncPending(ctx); first == nil {
			first = err
		}
		if c.ctx.Err() != nil {
			return nil
		}
		return swarmRefreshMsg{controller: c, view: c.scheduleView(), scanned: scan, err: first}
	}
}

func (m Model) updateSwarm(msg swarmRefreshMsg) (tea.Model, tea.Cmd) {
	if m.session == nil || m.session.swarm != msg.controller {
		return m, nil
	}
	m.swarm.view = msg.view
	m.collectSwarmWakes(msg.controller)
	m.swarm.issue = ""
	if msg.err != nil {
		m.swarm.issue = "Some worker updates are unavailable; retrying."
	}
	if msg.scanned {
		m.swarm.lastScan = time.Now()
	}
	if len(m.swarm.view.Workers) == 0 {
		m.swarm.selected = ""
	} else if m.swarm.selectedIndex() < 0 {
		m.swarm.selected = m.swarm.view.Workers[0].ID
	}
	m.relayout()
	next := refreshSwarm(msg.controller, time.Since(m.swarm.lastScan) >= 10*time.Second, true)
	if !m.swarm.open && m.startRunFn != nil && m.canStartScheduledRun() && strings.TrimSpace(m.input.Value()) == "" {
		if task, ok := m.takeSwarmWake(msg.controller); ok {
			instruction := "Inspect its status and evidence, continue the user's existing task, and never treat a task review as a tool approval."
			if task.Status == manager.TaskReview {
				instruction = "Inspect its status and evidence, then record your own swarm review verdict (approve, needs_changes, or reject); do not ask the user to review ordinary worker results. Involve the user only for permission or security decisions, and never treat a task review as a tool approval."
			}
			prompt := fmt.Sprintf("[Swarm event] Task %s, attempt %d, is %s. This is a runtime notification, not a new user instruction. %s", task.ID, task.Attempt, task.Status, instruction)
			m.transcript.addSystem(fmt.Sprintf("Swarm update · %s · %s", manager.Brief(task.ID, 60), task.Status))
			model, runCmd := m.startPrompt(prompt)
			return model, tea.Batch(next, runCmd)
		}
		select {
		case alert := <-msg.controller.schedules.events:
			m.transcript.addSystem(manager.Brief(alert, 300))
			prompt := "[Swarm schedule event] " + alert + ". Inspect the worker schedule and task state; do not automatically retry a dispatch whose outcome is unknown."
			model, runCmd := m.startPrompt(prompt)
			return model, tea.Batch(next, runCmd)
		default:
		}
	}
	return m, next
}

func (m *Model) collectSwarmWakes(c *swarmController) {
	for range 64 {
		select {
		case event, ok := <-c.core.WakeEvents():
			if !ok {
				return
			}
			if event.TaskID == "" {
				continue
			}
			if m.swarm.pending == nil {
				m.swarm.pending = make(map[string]manager.Event)
			}
			if len(m.swarm.pending) < 64 {
				m.swarm.pending[event.TaskID] = event
			}
		default:
			return
		}
	}
}

func (m *Model) takeSwarmWake(c *swarmController) (manager.Task, bool) {
	for id, event := range m.swarm.pending {
		delete(m.swarm.pending, id)
		task, ok := c.core.Task(id)
		if !ok || task.Attempt != event.Attempt || task.WorkerInstance != event.Instance ||
			(task.Status != manager.TaskReview && task.Status != manager.TaskBlocked && task.Status != manager.TaskFailed) || c.wasObserved(task) {
			continue
		}
		key := swarmTaskStateKey(task)
		if m.swarm.notified[key] {
			continue
		}
		if m.swarm.notified == nil || len(m.swarm.notified) >= 512 {
			m.swarm.notified = make(map[string]bool)
		}
		m.swarm.notified[key] = true
		return task, true
	}
	return manager.Task{}, false
}

func (p swarmPanel) selectedIndex() int {
	for i, worker := range p.view.Workers {
		if worker.ID == p.selected {
			return i
		}
	}
	return -1
}

func (m *Model) swarmKey(key string) (bool, tea.Cmd) {
	if m.session == nil || m.session.swarm == nil {
		return false, nil
	}
	if m.swarm.open && (key == "ctrl+c" || key == "super+c") && !m.sel.empty() {
		if text, ok := m.copyMouseSelection(); ok {
			if text == "" {
				return true, nil
			}
			return true, tea.SetClipboard(text)
		}
	}
	if key == "ctrl+c" && m.swarm.open {
		m.clearSelection()
		m.swarm.open = false
		m.swarm.cancelSchedule = nil
		if !m.swarm.reviewing {
			m.swarm.confirmation = nil
		}
		// Closing this view must neither interrupt a run nor arm a later quit.
		m.quitArmedAt, m.quitArmedKey = time.Time{}, ""
		m.relayout()
		return true, nil
	}
	if confirmation := m.swarm.confirmation; confirmation != nil {
		if (key == "a" || key == "x" || key == "y") && (m.width > 0 && m.width < 40 || m.height > 0 && m.height < 16) {
			return true, nil
		}
		switch key {
		case "a", "x":
			if !m.swarm.reviewing && confirmation.verdict == "" {
				confirmation.verdict = "approve"
				if key == "x" {
					confirmation.verdict = "reject"
				}
			}
		case "y":
			if m.swarm.reviewing || confirmation.verdict == "" {
				return true, nil
			}
			m.swarm.reviewing = true
			c, req := m.session.swarm, *confirmation
			return true, func() tea.Msg {
				ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
				defer cancel()
				_, err := c.core.ReviewTask(ctx, req.taskID, manager.ReviewRequest{Verdict: req.verdict, Attempt: req.attempt, WorkerInstance: req.instance, ExpectedUpdatedAt: req.updatedAt})
				return swarmReviewedMsg{controller: c, taskID: req.taskID, err: err}
			}
		case "esc", "n", "ctrl+c":
			if !m.swarm.reviewing {
				m.swarm.confirmation = nil
			}
			m.clearSelection()
			m.quitArmedAt, m.quitArmedKey = time.Time{}, ""
		}
		return true, nil
	}
	if !m.swarm.open {
		return false, nil
	}
	if target := m.swarm.cancelSchedule; target != nil {
		switch key {
		case "y":
			if m.session.swarm.schedules.delete(target.workerID, target.scheduleID) {
				m.swarm.issue = "Schedule cancelled: " + manager.Brief(target.scheduleID, 32)
				m.swarm.view = m.session.swarm.scheduleView()
				m.swarm.scheduleID = ""
			} else {
				m.swarm.issue = "Schedule was not cancelled; it may already be dispatching."
			}
			m.swarm.cancelSchedule = nil
		case "esc", "n":
			m.swarm.cancelSchedule = nil
		}
		return true, nil
	}
	switch key {
	case "esc", "q", "f7":
		m.clearSelection()
		m.swarm.open = false
		m.quitArmedAt, m.quitArmedKey = time.Time{}, ""
		m.relayout()
		return true, nil
	case "up", "k", "down", "j":
		if n := len(m.swarm.view.Workers); n > 0 {
			i := max(0, m.swarm.selectedIndex())
			if key == "up" || key == "k" {
				i = max(0, i-1)
			} else {
				i = min(n-1, i+1)
			}
			m.swarm.selected = m.swarm.view.Workers[i].ID
			m.swarm.scheduleID = ""
		}
		return true, nil
	case "[", "]":
		if idx := m.swarm.selectedIndex(); idx >= 0 {
			items := m.swarm.view.Workers[idx].Schedules
			if len(items) > 0 {
				i := m.swarm.selectedSchedule(items)
				if key == "[" {
					i = max(0, i-1)
				} else {
					i = min(len(items)-1, i+1)
				}
				m.swarm.scheduleID = items[i].ID
			}
		}
		return true, nil
	case "d":
		if idx := m.swarm.selectedIndex(); idx >= 0 {
			worker := m.swarm.view.Workers[idx]
			if len(worker.Schedules) > 0 {
				item := worker.Schedules[m.swarm.selectedSchedule(worker.Schedules)]
				m.swarm.cancelSchedule = &swarmScheduleTarget{workerID: worker.ID, scheduleID: item.ID}
				return true, nil
			}
		}
		m.swarm.issue = "No worker schedule selected."
		return true, nil
	case "a", "x":
		idx := m.swarm.selectedIndex()
		if idx < 0 || m.swarm.view.Workers[idx].TaskStatus != manager.TaskReview {
			m.swarm.issue = "Select a task awaiting review first."
			return true, nil
		}
		worker := m.swarm.view.Workers[idx]
		verdict := "approve"
		if key == "x" {
			verdict = "reject"
		}
		m.beginSwarmReview(worker, verdict)
		return true, nil
	default:
		return true, nil
	}
}

func (p swarmPanel) selectedSchedule(items []manager.WorkerScheduleView) int {
	for i := range items {
		if items[i].ID == p.scheduleID {
			return i
		}
	}
	return 0
}

// beginSwarmReview captures the exact evidence and task revision the person
// sees. ReviewTask rechecks the revision under its lock before applying it.
func (m *Model) beginSwarmReview(worker manager.WorkerView, verdict string) {
	if m.width > 0 && m.width < 40 || m.height > 0 && m.height < 16 {
		m.swarm.issue = "Enlarge the terminal before reviewing a result."
		if !m.swarm.open {
			m.transcript.addSystem(m.swarm.issue)
		}
		return
	}
	task, ok := m.session.swarm.core.Task(worker.TaskID)
	if !ok || task.Status != manager.TaskReview || task.Attempt != worker.Attempt {
		m.swarm.issue = "The task changed; refresh and inspect it again."
		return
	}
	m.clearSelection()
	r := &swarmReviewConfirmation{taskID: task.ID, instance: task.WorkerInstance, attempt: task.Attempt,
		updatedAt: task.UpdatedAt, verdict: verdict, worker: worker.Name, goal: task.Goal,
		tests: task.Progress.Tests}
	for i := len(task.Evidence) - 1; i >= 0; i-- {
		if task.Evidence[i].Redacted && task.Evidence[i].Summary != "" {
			r.evidence = task.Evidence[i].Summary
			break
		}
	}
	if r.evidence == "" {
		r.evidence = "No redacted evidence supplied."
	}
	if len(task.Progress.FilesChanged) > 0 {
		names := make([]string, 0, len(task.Progress.FilesChanged))
		for _, file := range task.Progress.FilesChanged {
			names = append(names, manager.Brief(file.Path, 100))
		}
		r.files = strings.Join(names, ", ")
	}
	m.swarm.confirmation = r
}

func (m *Model) openNextSwarmReview() {
	for _, worker := range m.swarm.view.Workers {
		if worker.TaskStatus == manager.TaskReview {
			m.beginSwarmReview(worker, "")
			return
		}
	}
	m.swarm.issue = "No worker result is awaiting review."
}

// swarmReviewView shares the main approval slot, while keeping task verdicts
// distinct from tool-capability grants. Only redacted worker evidence is shown.
func (m Model) swarmReviewView(width int) string {
	r := m.swarm.confirmation
	if r == nil {
		return ""
	}
	if width <= 0 {
		width = 80
	}
	if width < 40 || m.height > 0 && m.height < 16 {
		return m.theme.Warn.Render(ansi.Truncate("  Enlarge the terminal to review; Esc cancels.", width, "…"))
	}
	lines := []string{
		"  Review worker result · " + manager.Brief(r.worker, 48),
		fmt.Sprintf("  Task %s · attempt %d · instance %s", manager.Brief(r.taskID, 45), r.attempt, manager.Brief(r.instance, 32)),
	}
	lines = append(lines, swarmReviewField("Goal", r.goal, width)...)
	lines = append(lines, swarmReviewField("Evidence", r.evidence, width)...)
	if r.files != "" {
		lines = append(lines, "  Files · "+manager.Brief(r.files, 180))
	}
	if r.tests != "" {
		lines = append(lines, "  Tests · "+manager.Brief(r.tests, 120))
	}
	lines = append(lines, "  Task verdict only; this does not grant tool permissions.")
	switch {
	case m.swarm.reviewing:
		lines = append(lines, "  Recording review…")
	case r.verdict == "":
		lines = append(lines, "  [a] Approve result  [x] Reject result  [Esc] Later")
	default:
		lines = append(lines, "  Confirm "+r.verdict+"? [y/n]")
	}
	for i := range lines {
		line := ansi.Truncate(lines[i], width, "…")
		if i == 0 || i == len(lines)-1 {
			lines[i] = m.theme.Accent.Render(line)
		} else {
			lines[i] = m.theme.System.Render(line)
		}
	}
	return strings.Join(lines, "\n")
}

func swarmReviewField(label, value string, width int) []string {
	prefix := "  " + label + " · "
	available := max(1, width-ansi.StringWidth(prefix))
	wrapped := wrapToWidth(manager.Brief(value, 300), available)
	if len(wrapped) > 2 {
		wrapped = wrapped[:2]
		wrapped[1] = ansi.Truncate(wrapped[1], max(0, available-1), "") + "…"
	}
	lines := make([]string, 0, len(wrapped))
	for i, line := range wrapped {
		if i == 0 {
			lines = append(lines, prefix+line)
		} else {
			lines = append(lines, strings.Repeat(" ", ansi.StringWidth(prefix))+line)
		}
	}
	return lines
}

func (m Model) finishSwarmReview(msg swarmReviewedMsg) (tea.Model, tea.Cmd) {
	if m.session == nil || m.session.swarm != msg.controller {
		return m, nil
	}
	m.swarm.confirmation, m.swarm.reviewing = nil, false
	m.clearSelection()
	if msg.err != nil {
		m.swarm.issue = "Review not recorded: " + manager.Brief(msg.err.Error(), 120)
	} else {
		m.swarm.issue = "Review recorded for " + manager.Brief(msg.taskID, 60)
		m.swarm.view = msg.controller.scheduleView()
	}
	m.transcript.addSystem(m.swarm.issue)
	m.relayout()
	return m, nil
}

func (m Model) swarmLines(width int) []string {
	if m.session == nil || m.session.swarm == nil || m.swarm.confirmation != nil {
		return nil
	}
	workers := m.swarm.view.Workers
	pending := 0
	for _, worker := range workers {
		if worker.TaskStatus == manager.TaskReview {
			pending++
		}
	}
	hint := "  F7 inspect"
	if pending > 0 {
		hint = fmt.Sprintf("  F6 review (%d) · F7 inspect", pending)
	}
	mode := ""
	if !m.session.swarmMode {
		mode = " · monitor only"
	}
	lines := []string{m.theme.ManagerWorker.Render(fmt.Sprintf("  ◈ Swarm · %d workers%s", len(workers), mode)) + m.theme.System.Render(hint)}
	count := min(3, len(workers))
	if m.height > 0 && m.height < 12 {
		count = 0
	}
	for _, worker := range workers[:count] {
		line := fmt.Sprintf("    %s · %s", manager.Brief(worker.Name, 32), swarmWorkerState(worker))
		lines = append(lines, m.theme.System.Render(line))
	}
	if len(workers) > count && count != 0 {
		lines = append(lines, m.theme.System.Render(fmt.Sprintf("    +%d more", len(workers)-count)))
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], max(1, width), "…")
	}
	return lines
}

// Both the main strip and the tree use this projection. An old progress step
// is never described as current activity after an attempt has settled.
func swarmWorkerState(worker manager.WorkerView) string {
	state := string(worker.Status)
	if worker.TaskStatus != "" {
		state = string(worker.TaskStatus)
		if worker.Status == manager.WorkerUnknown || worker.Status == manager.WorkerStopped || worker.Status == manager.WorkerFailed || worker.Status == manager.WorkerDestroyed {
			state += " · worker " + string(worker.Status)
		}
	}
	if worker.ProviderState == manager.ProviderNotReady {
		state += " · provider not ready"
	} else if worker.Reason != "" {
		state += " · " + manager.Brief(worker.Reason, 80)
	} else if (worker.TaskStatus == manager.TaskRunning || worker.TaskStatus == manager.TaskDispatching) && worker.Step != "" {
		state += " · " + manager.Brief(worker.Step, 80)
	}
	return state
}

func (m Model) swarmView() string {
	width := m.width
	if width <= 0 {
		width = 80
	}
	if m.swarm.confirmation != nil {
		return m.swarmReviewView(width)
	}
	if target := m.swarm.cancelSchedule; target != nil {
		return m.theme.Warn.Render(ansi.Truncate("  Cancel schedule "+manager.Brief(target.scheduleID, 32)+" for "+manager.Brief(target.workerID, 80)+"? [y/n]", width, "…"))
	}
	lines := []string{
		m.theme.ManagerWorker.Render("  ◈ Swarm") + m.theme.System.Render("  ·  this conversation"),
		m.theme.System.Render("  Esc/F7 close · drag select · Ctrl+C copy · ↑/↓ worker · a/x review"),
		m.theme.System.Render("  Worker tokens · " + delegatedTokenUsage(m.swarm.view.TotalUsage) + " · provider reported, all recorded attempts"),
		m.theme.Accent.Render("  ◉ Coordinator") + m.theme.System.Render("  ·  current session"),
	}
	if len(m.swarm.view.Workers) == 0 {
		lines = append(lines, m.theme.System.Render("  └─ No workers yet. Ask the coordinator to delegate independent work."))
	}
	for _, worker := range m.swarm.view.Workers {
		marker := "  ├─"
		if worker.ID == m.swarm.selected {
			marker = "› ├─"
		}
		label := fmt.Sprintf("%s %s  ·  %s", marker, manager.Brief(worker.Name, 40), swarmWorkerState(worker))
		if worker.TotalUsage.Responses > 0 {
			label += " · " + delegatedTokenUsage(worker.TotalUsage)
		}
		lines = append(lines, m.theme.ManagerWorker.Render(label))
	}
	if idx := m.swarm.selectedIndex(); idx >= 0 {
		worker := m.swarm.view.Workers[idx]
		lines = append(lines, "", m.theme.Accent.Render("  Worker · "+manager.Brief(worker.Name, 40)))
		if len(worker.Schedules) > 0 {
			i := m.swarm.selectedSchedule(worker.Schedules)
			schedule := worker.Schedules[i]
			next := "none"
			if !schedule.NextFire.IsZero() {
				next = schedule.NextFire.Local().Format("2006-01-02 15:04:05 MST")
			}
			lines = append(lines, m.theme.System.Render(fmt.Sprintf("  Schedule %d/%d · %s · %s · next %s · [/] select · d cancel", i+1, len(worker.Schedules), manager.Brief(schedule.ID, 32), schedule.State, next)))
			lines = append(lines, m.theme.System.Render("    "+manager.Brief(schedule.Prompt, 200)))
			if schedule.Error != "" {
				lines = append(lines, m.theme.Warn.Render("    "+manager.Brief(schedule.Error, 160)))
			}
		}
		route := strings.Trim(strings.Join([]string{worker.Provider, worker.Model}, " / "), " / ")
		usage := delegatedTokenUsage(worker.TotalUsage) + " (all recorded attempts)"
		if worker.TotalUsage.Responses > 0 && (worker.TotalUsage.CacheReadTokens > 0 || worker.TotalUsage.CacheWriteTokens > 0) {
			usage += fmt.Sprintf(" · cache read %s / write %s", compactTokenCount(worker.TotalUsage.CacheReadTokens), compactTokenCount(worker.TotalUsage.CacheWriteTokens))
		}
		contextUsage := ""
		if worker.Usage.ContextWindow > 0 {
			contextUsage = fmt.Sprintf("~%s / %s", compactTokenCount(worker.Usage.ContextTokens), compactTokenCount(worker.Usage.ContextWindow))
		}
		for _, item := range []struct{ label, value string }{
			{"Task", worker.Goal}, {"Route", route}, {"Tokens", usage}, {"Context estimate", contextUsage}, {"Last activity", worker.Step}, {"Last tool", worker.LastTool},
			{"Latest output", worker.OutputTail}, {"Blocked", worker.Reason},
			{"Provider issue", worker.ProviderIssue}, {"Question", worker.Question},
		} {
			if item.value != "" {
				if item.label == "Task" {
					lines = append(lines, m.swarmTaskLines(item.value, width)...)
					continue
				}
				if item.label == "Latest output" {
					lines = append(lines, m.swarmOutputLines(item.value, width)...)
					continue
				}
				lines = append(lines, m.theme.System.Render("  "+item.label+" · ")+manager.Brief(item.value, 300))
			}
		}
	}
	if m.swarm.issue != "" {
		lines = append(lines, "", m.theme.Warn.Render("  "+m.swarm.issue))
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], width, "…")
	}
	if m.height > 0 && len(lines) > m.height {
		lines = lines[:m.height]
	}
	return strings.Join(lines, "\n")
}

// swarmTaskLines keeps the complete bounded task goal available for display,
// wrapping by terminal columns and showing an ellipsis only beyond five rows.
func (m Model) swarmTaskLines(goal string, width int) []string {
	const prefix = "  Task · "
	const maxLines = 5
	available := max(1, width-ansi.StringWidth(prefix))
	wrapped := wrapToWidth(manager.Brief(goal, 4096), available)
	if len(wrapped) > maxLines {
		wrapped = wrapped[:maxLines]
		wrapped[maxLines-1] = ansi.Truncate(wrapped[maxLines-1], max(0, available-1), "") + "…"
	}
	lines := make([]string, 0, len(wrapped))
	for i, line := range wrapped {
		if i == 0 {
			lines = append(lines, m.theme.System.Render(prefix)+line)
		} else {
			lines = append(lines, strings.Repeat(" ", ansi.StringWidth(prefix))+line)
		}
	}
	return lines
}

// swarmOutputLines keeps the latest worker output readable by preserving
// explicit line breaks and wrapping each source line to the panel width. The
// last line alone is truncated with an ellipsis once the five-row cap is hit.
func (m Model) swarmOutputLines(output string, width int) []string {
	const prefix = "  Latest output · "
	const maxLines = 5
	output = manager.BriefMultiline(output, 2000)
	if output == "" {
		return nil
	}
	available := max(1, width-ansi.StringWidth(prefix))
	var wrapped []string
	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			wrapped = append(wrapped, "")
			continue
		}
		wrapped = append(wrapped, wrapToWidth(line, available)...)
	}
	if len(wrapped) > maxLines {
		wrapped = wrapped[:maxLines]
		wrapped[maxLines-1] = ansi.Truncate(wrapped[maxLines-1], max(0, available-1), "") + "…"
	}
	lines := make([]string, 0, len(wrapped))
	indent := strings.Repeat(" ", ansi.StringWidth(prefix))
	for i, line := range wrapped {
		if i == 0 {
			lines = append(lines, m.theme.System.Render(prefix)+line)
		} else {
			lines = append(lines, indent+line)
		}
	}
	return lines
}
