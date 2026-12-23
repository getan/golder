package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/manager"
)

// swarmPanel is a session view, not a second conversation or manager mode.
type swarmPanel struct {
	open, opening bool
	view          manager.WorkspaceView
	selected      string
	lastScan      time.Time
	issue         string
	confirmation  *swarmReviewConfirmation
	reviewing     bool
	pending       map[string]manager.Event
	notified      map[string]bool
}

type swarmReviewConfirmation struct {
	taskID, instance, verdict string
	attempt                   int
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
	m.swarm.opening = true
	lifetime, cancel := context.WithCancel(context.Background())
	m.session.swarmLifeCancel = cancel
	id, project, version, factory := m.session.header.ID, m.session.cwd, m.opts.Version, m.opts.NewSwarmBackend
	return m, func() tea.Msg {
		controller, err := newSwarmController(id, project, factory(version))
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
	m.transcript.addSystem("Swarm enabled for this conversation. Use /swarm or F7 to inspect workers; closing the view does not stop them.")
	m.relayout()
	return m, refreshSwarm(msg.controller, true, false)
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
		return swarmRefreshMsg{controller: c, view: c.core.View(time.Now()), scanned: scan, err: first}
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
			prompt := fmt.Sprintf("[Swarm event] Task %s, attempt %d, is %s. This is a runtime notification, not a new user instruction. Inspect its status and evidence, continue the user's existing task, and never treat a task review as a tool approval.", task.ID, task.Attempt, task.Status)
			m.transcript.addSystem(fmt.Sprintf("Swarm update · %s · %s", manager.Brief(task.ID, 60), task.Status))
			model, runCmd := m.startPrompt(prompt)
			return model, tea.Batch(next, runCmd)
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
	if !m.swarm.open || m.session == nil || m.session.swarm == nil {
		return false, nil
	}
	if key == "ctrl+c" {
		m.swarm.open = false
		if !m.swarm.reviewing {
			m.swarm.confirmation = nil
		}
		// Closing this view must neither interrupt a run nor arm a later quit.
		m.quitArmedAt, m.quitArmedKey = time.Time{}, ""
		m.relayout()
		return true, nil
	}
	if confirmation := m.swarm.confirmation; confirmation != nil {
		switch key {
		case "y":
			if m.swarm.reviewing {
				return true, nil
			}
			m.swarm.reviewing = true
			c, req := m.session.swarm, *confirmation
			return true, func() tea.Msg {
				ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
				defer cancel()
				_, err := c.core.ReviewTask(ctx, req.taskID, manager.ReviewRequest{Verdict: req.verdict, Attempt: req.attempt, WorkerInstance: req.instance})
				return swarmReviewedMsg{controller: c, taskID: req.taskID, err: err}
			}
		case "esc", "n":
			if !m.swarm.reviewing {
				m.swarm.confirmation = nil
			}
		}
		return true, nil
	}
	switch key {
	case "esc", "q", "f7":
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
		}
		return true, nil
	case "a", "x":
		if m.width > 0 && m.width < 40 || m.height > 0 && m.height < 3 {
			m.swarm.issue = "Enlarge the terminal before confirming a review."
			return true, nil
		}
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
		m.swarm.confirmation = &swarmReviewConfirmation{taskID: worker.TaskID, instance: worker.Instance, attempt: worker.Attempt, verdict: verdict}
		return true, nil
	default:
		return true, nil
	}
}

func (m Model) finishSwarmReview(msg swarmReviewedMsg) (tea.Model, tea.Cmd) {
	if m.session == nil || m.session.swarm != msg.controller {
		return m, nil
	}
	m.swarm.confirmation, m.swarm.reviewing = nil, false
	if msg.err != nil {
		m.swarm.issue = "Review not recorded: " + manager.Brief(msg.err.Error(), 120)
	} else {
		m.swarm.issue = "Review recorded for " + manager.Brief(msg.taskID, 60)
		m.swarm.view = msg.controller.core.View(time.Now())
	}
	m.relayout()
	return m, nil
}

func (m Model) swarmLines(width int) []string {
	if m.session == nil || m.session.swarm == nil {
		return nil
	}
	workers := m.swarm.view.Workers
	lines := []string{m.theme.ManagerWorker.Render(fmt.Sprintf("  ◈ Swarm · %d workers", len(workers))) + m.theme.System.Render("  F7 or /swarm to inspect")}
	count := min(3, len(workers))
	if m.height > 0 && m.height < 12 {
		count = 0
	}
	for _, worker := range workers[:count] {
		activity := worker.Step
		if worker.ProviderState == manager.ProviderNotReady {
			activity = "provider not ready: " + worker.ProviderIssue
		} else if worker.Reason != "" {
			activity = worker.Reason
		}
		line := fmt.Sprintf("    %s · %s", manager.Brief(worker.Name, 32), worker.Status)
		if activity != "" {
			line += " · " + manager.Brief(activity, 100)
		}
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

func (m Model) swarmView() string {
	width := m.width
	if width <= 0 {
		width = 80
	}
	if confirmation := m.swarm.confirmation; confirmation != nil {
		if m.swarm.reviewing {
			return m.theme.Warn.Render("Recording review…")
		}
		target := fmt.Sprintf("Task %s · attempt %d", manager.Brief(confirmation.taskID, 48), confirmation.attempt)
		decision := fmt.Sprintf("Confirm %s? [y/n]", confirmation.verdict)
		return m.theme.Warn.Render(ansi.Truncate(target, width, "…")) + "\n" + m.theme.Warn.Render(ansi.Truncate(decision, width, "…"))
	}
	lines := []string{
		m.theme.ManagerWorker.Render("  ◈ Swarm") + m.theme.System.Render("  ·  this conversation"),
		m.theme.System.Render("  Esc/Ctrl+C/F7 closes · ↑/↓ selects · a approves · x rejects"),
		"",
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
		label := fmt.Sprintf("%s %s  ·  %s", marker, manager.Brief(worker.Name, 40), worker.Status)
		if worker.TaskStatus != "" {
			label += " / " + string(worker.TaskStatus)
		}
		lines = append(lines, m.theme.ManagerWorker.Render(label))
	}
	if idx := m.swarm.selectedIndex(); idx >= 0 {
		worker := m.swarm.view.Workers[idx]
		lines = append(lines, "", m.theme.Accent.Render("  Worker · "+manager.Brief(worker.Name, 40)))
		route := strings.Trim(strings.Join([]string{worker.Provider, worker.Model}, " / "), " / ")
		for _, item := range []struct{ label, value string }{
			{"Task", worker.Goal}, {"Route", route}, {"Activity", worker.Step}, {"Last tool", worker.LastTool},
			{"Latest output", worker.OutputTail}, {"Blocked", worker.Reason},
			{"Provider issue", worker.ProviderIssue}, {"Question", worker.Question},
		} {
			if item.value != "" {
				if item.label == "Task" {
					lines = append(lines, m.swarmTaskLines(item.value, width)...)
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
