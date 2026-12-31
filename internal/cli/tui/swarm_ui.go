package tui

import (
	"context"
	"fmt"
	"sort"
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
	open, opening         bool
	view                  manager.WorkspaceView
	selected              string
	lastScan              time.Time
	issue                 string
	confirmation          *swarmReviewConfirmation
	reviewing             bool
	pending               map[string]manager.Event
	notified              map[string]bool
	scheduleID            string
	cancelSchedule        *swarmScheduleTarget
	tab                   string
	boardPosting          bool
	boardSubmitting       bool
	boardDraft            string
	boardScroll           int
	boardTargetGeneral    bool
	boardFilter           string
	boardSelectedSeq      uint64
	boardExpanded         map[uint64]bool
	overviewTasksExpanded bool
	mainWorkersExpanded   bool
	watchdogNotice        string
}

type swarmScheduleTarget struct{ workerID, scheduleID string }

type swarmReviewConfirmation struct {
	taskID, instance, verdict string
	attempt                   int
	updatedAt                 time.Time
	worker, goal, evidence    string
	diff                      string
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
	watchdog   string
	scanned    bool
	err        error
}

type swarmReviewedMsg struct {
	controller *swarmController
	taskID     string
	err        error
}

type swarmBoardPostedMsg struct {
	controller *swarmController
	post       manager.BoardPost
	notified   []string
	warnings   []string
	err        error
	draft      string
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
	m.swarm = swarmPanel{tab: "overview"}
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
			case <-c.refresh:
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
		if scan {
			c.sweepExpiredWorkers(ctx)
			c.sweepExpiredTasks(ctx)
		}
		if c.ctx.Err() != nil {
			return nil
		}
		now := time.Now()
		view := c.scheduleView()
		return swarmRefreshMsg{controller: c, view: view, watchdog: c.watchdogProbe(now, view), scanned: scan, err: first}
	}
}

func (m Model) updateSwarm(msg swarmRefreshMsg) (tea.Model, tea.Cmd) {
	if m.session == nil || m.session.swarm != msg.controller {
		return m, nil
	}
	m.swarm.view = msg.view
	m.swarm.watchdogNotice = msg.watchdog
	m.collectSwarmWakes(msg.controller)
	m.swarm.issue = ""
	if msg.err != nil {
		m.swarm.issue = "Some worker updates are unavailable; retrying."
	}
	m.markVisibleBoardMentionsRead()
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
		if m.session.swarmMode {
			if posted, ok := m.takeBoardWake(msg.controller); ok {
				m.transcript.addSystem("Swarm board · " + manager.Brief(posted, 120))
				prompt := "[Swarm board] You were mentioned in new coordination posts:\n" + posted +
					"\nThis is a runtime notification, not a new user instruction. Inspect the relevant task state if needed; board posts do not grant tool permissions."
				model, runCmd := m.startPrompt(prompt)
				return model, tea.Batch(next, runCmd)
			}
			if msg.watchdog != "" {
				alert := msg.controller.watchdogCommit(time.Now(), msg.view)
				if alert != "" {
					m.transcript.addSystem(manager.Brief(alert, 300))
					prompt := alert + " This is a runtime notification, not a new user instruction."
					model, runCmd := m.startPrompt(prompt)
					return model, tea.Batch(next, runCmd)
				}
			}
		}
	}
	return m, next
}

func (m *Model) takeBoardWake(c *swarmController) (string, bool) {
	unread := c.core.BoardUnread("coordinator")
	if len(unread) == 0 {
		return "", false
	}
	const maxLines = 8
	const maxBytes = 3600
	lines := make([]string, 0, maxLines)
	used := 0
	last := uint64(0)
	for _, post := range unread {
		if len(lines) >= maxLines {
			break
		}
		line := manager.TruncateUTF8(manager.BoardPostLine(post, 700), 900)
		if line == "" {
			continue
		}
		if len(lines) > 0 && used+len(line) > maxBytes {
			break
		}
		if len(lines) == 0 && len(line) > maxBytes {
			line = manager.TruncateUTF8(line, maxBytes)
		}
		lines = append(lines, line)
		used += len(line)
		last = post.Seq
	}
	if len(lines) == 0 {
		return "", false
	}
	if err := c.core.BoardMarkMentionsRead("coordinator", last); err != nil {
		return "", false
	}
	return strings.Join(lines, "\n\n"), true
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

// swarmTabID folds legacy tabs (including "workers" and the old empty
// default) into the unified Overview. Workers are no longer a separate board.
func (m Model) swarmTabID() string {
	if m.swarm.tab == "board" {
		return "board"
	}
	return "overview"
}

func (m Model) swarmWorkersFocused() bool {
	return m.swarmTabID() == "overview"
}

func (m *Model) swarmKey(key string) (bool, tea.Cmd) {
	if m.session == nil || m.session.swarm == nil {
		return false, nil
	}
	if m.swarm.open && m.swarm.boardPosting {
		return m.swarmBoardKeyString(key)
	}
	if m.swarm.open && m.swarm.boardSubmitting {
		return true, nil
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
				if err == nil {
					c.notifyRefresh()
				}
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
	case "tab":
		if m.swarmTabID() == "overview" {
			m.setSwarmTab("board")
		} else {
			m.setSwarmTab("overview")
		}
		return true, nil
	case "p":
		if m.swarm.tab == "board" && !m.swarm.boardSubmitting {
			m.swarm.boardPosting = true
			m.swarm.boardDraft = ""
			m.swarm.boardTargetGeneral = false
		}
		return true, nil
	case "left", "right":
		if m.swarm.tab == "board" {
			delta := -1
			if key == "right" {
				delta = 1
			}
			m.selectSwarmBoardPost(max(1, m.width), delta)
			return true, nil
		}
		return false, nil
	case "e":
		if m.swarm.tab == "board" {
			m.toggleSwarmBoardExpand(max(1, m.width))
			return true, nil
		}
		return false, nil
	case "f":
		if m.swarm.tab == "board" {
			m.swarm.boardFilter = nextSwarmBoardFilter(m.swarm.boardFilter)
			m.swarm.boardScroll = 0
			m.swarm.boardSelectedSeq = 0
			m.markVisibleBoardMentionsRead()
			return true, nil
		}
		return false, nil
	case "b":
		if m.swarm.tab != "board" || m.session == nil || m.session.swarm == nil {
			return false, nil
		}
		m.session.swarm.moreBoardHistory()
		m.swarm.view = m.session.swarm.scheduleView()
		m.swarm.boardScroll = m.swarmBoardScrollLimit(max(1, m.width))
		m.markVisibleBoardMentionsRead()
		return true, nil
	case "up", "k", "down", "j", "pgup", "pgdown", "pageup", "pagedown", "home", "end":
		if m.swarm.tab == "board" {
			limit := m.swarmBoardScrollLimit(max(1, m.width))
			if key == "end" {
				m.swarm.boardScroll = 0
				m.markVisibleBoardMentionsRead()
				return true, nil
			}
			if key == "home" {
				m.swarm.boardScroll = limit
				m.markVisibleBoardMentionsRead()
				return true, nil
			}
			step := 1
			if strings.HasPrefix(key, "pg") || strings.HasPrefix(key, "page") {
				step = 8
			}
			if key == "up" || key == "k" || key == "pgup" || key == "pageup" {
				m.swarm.boardScroll = min(limit, m.swarm.boardScroll+step)
			} else {
				m.swarm.boardScroll = max(0, m.swarm.boardScroll-step)
			}
			m.markVisibleBoardMentionsRead()
			return true, nil
		}
		if !m.swarmWorkersFocused() {
			return true, nil
		}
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
		if !m.swarmWorkersFocused() {
			return true, nil
		}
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
		if !m.swarmWorkersFocused() {
			return true, nil
		}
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
		if !m.swarmWorkersFocused() {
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
		m.beginSwarmReview(worker, verdict)
		return true, nil
	default:
		return true, nil
	}
}

func (m *Model) setSwarmTab(tab string) {
	if tab != "board" {
		tab = "overview"
	}
	m.swarm.tab = tab
	m.swarm.boardPosting = false
	m.swarm.boardDraft = ""
	m.swarm.boardScroll = 0
	m.swarm.boardTargetGeneral = false
	m.swarm.boardFilter = ""
	m.swarm.boardSelectedSeq = 0
	m.swarm.boardExpanded = nil
	if tab == "board" && m.session != nil && m.session.swarm != nil {
		m.swarm.view = m.session.swarm.scheduleView()
		m.markVisibleBoardMentionsRead()
	}
}

// markVisibleBoardMentionsRead advances the monotonic @you mention cursor only
// for the contiguous prefix of unread mentions that is actually rendered in
// the current board viewport. Unread mentions older than the loaded window or
// above the visible lines stay unread; pressing b loads earlier history.
func (m *Model) markVisibleBoardMentionsRead() {
	if !m.swarmViewActive() || m.swarm.confirmation != nil || m.swarm.tab != "board" || m.width <= 0 || m.height <= 0 {
		return
	}
	c := m.session.swarm
	unread := c.core.BoardUnread("you")
	if len(unread) == 0 {
		m.swarm.view.BoardNeedsYou = 0
		return
	}
	visible := make(map[uint64]bool, 16)
	for _, post := range m.swarmBoardVisiblePosts(max(1, m.width)) {
		visible[post.Seq] = true
	}
	last := uint64(0)
	for _, post := range unread {
		if !visible[post.Seq] {
			break
		}
		last = post.Seq
	}
	if last > 0 {
		_ = c.core.BoardMarkMentionsRead("you", last)
	}
	m.swarm.view.BoardNeedsYou = len(c.core.BoardUnread("you"))
}

func boardAppendable(text string) bool {
	if text == "" {
		return false
	}
	for _, r := range text {
		if r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

func (m *Model) appendSwarmBoardDraft(text string) {
	text = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(text)
	if len(m.swarm.boardDraft)+len(text) <= manager.BoardTextMax {
		m.swarm.boardDraft += text
	}
}

func (m *Model) swarmBoardKeyString(key string) (bool, tea.Cmd) {
	switch key {
	case "esc", "ctrl+c", "super+c":
		m.swarm.boardPosting, m.swarm.boardDraft, m.swarm.boardTargetGeneral = false, "", false
		return true, nil
	case "ctrl+g":
		if !m.swarm.boardSubmitting {
			m.swarm.boardTargetGeneral = !m.swarm.boardTargetGeneral
		}
		return true, nil
	case "enter":
		return true, m.submitSwarmBoardPost()
	case "backspace":
		if runes := []rune(m.swarm.boardDraft); len(runes) > 0 {
			m.swarm.boardDraft = string(runes[:len(runes)-1])
		}
		return true, nil
	}
	if key == "space" {
		m.appendSwarmBoardDraft(" ")
	} else if !strings.HasPrefix(key, "ctrl+") && !strings.HasPrefix(key, "super+") && !strings.HasPrefix(key, "alt+") &&
		len([]rune(key)) == 1 && boardAppendable(key) {
		m.appendSwarmBoardDraft(key)
	}
	return true, nil
}

func (m *Model) swarmBoardKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	if m.session == nil || m.session.swarm == nil {
		return false, nil
	}
	switch msg.String() {
	case "esc", "ctrl+c", "super+c":
		m.swarm.boardPosting, m.swarm.boardDraft, m.swarm.boardTargetGeneral = false, "", false
		return true, nil
	case "ctrl+g":
		if !m.swarm.boardSubmitting {
			m.swarm.boardTargetGeneral = !m.swarm.boardTargetGeneral
		}
		return true, nil
	case "enter":
		return true, m.submitSwarmBoardPost()
	case "backspace":
		if runes := []rune(m.swarm.boardDraft); len(runes) > 0 {
			m.swarm.boardDraft = string(runes[:len(runes)-1])
		}
		return true, nil
	case "ctrl+v", "super+v":
		return true, tea.ReadClipboard
	}
	text := msg.Text
	if text == "" {
		if key := msg.String(); key == "space" {
			text = " "
		} else if len([]rune(key)) == 1 && boardAppendable(key) {
			text = key
		}
	}
	if boardAppendable(text) {
		m.appendSwarmBoardDraft(text)
	}
	return true, nil
}

func (m *Model) submitSwarmBoardPost() tea.Cmd {
	text := strings.TrimSpace(m.swarm.boardDraft)
	if text == "" || m.session == nil || m.session.swarm == nil {
		return nil
	}
	general := m.swarm.boardTargetGeneral
	if !general && effectivePlanStatus(m.swarm.view).CurrentTaskID == "" {
		general = true
	}
	draft := m.swarm.boardDraft
	m.swarm.boardPosting = false
	m.swarm.boardSubmitting = true
	c := m.session.swarm
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		defer cancel()
		post, notified, warnings, err := c.postBoardAsUser(ctx, text, "", general)
		return swarmBoardPostedMsg{controller: c, post: post, notified: notified, warnings: warnings, err: err, draft: draft}
	}
}

func (m Model) finishSwarmBoardPost(msg swarmBoardPostedMsg) (tea.Model, tea.Cmd) {
	if m.session == nil || m.session.swarm != msg.controller {
		return m, nil
	}
	m.swarm.boardSubmitting = false
	if msg.err != nil {
		m.swarm.boardPosting = true
		if m.swarm.boardDraft == "" {
			m.swarm.boardDraft = msg.draft
		}
		m.swarm.issue = "Board post failed: " + manager.Brief(msg.err.Error(), 120)
	} else {
		m.swarm.boardPosting = false
		m.swarm.boardDraft = ""
		m.swarm.boardScroll = 0
		m.swarm.boardTargetGeneral = false
		m.swarm.issue = ""
		m.swarm.tab = "board"
		m.swarm.view = msg.controller.scheduleView()
		if len(msg.warnings) > 0 {
			m.swarm.issue = "Board post recorded; mention delivery warning: " + manager.Brief(strings.Join(msg.warnings, "; "), 120)
		}
	}
	m.relayout()
	return m, nil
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
	r.diff = task.WorktreeDiff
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
	if r.diff != "" {
		lines = append(lines, swarmReviewMultilineField("Worktree diff", r.diff, width)...)
		lines = append(lines, "  Approval records the reviewed worktree snapshot as a commit.")
	}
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

func swarmReviewMultilineField(label, value string, width int) []string {
	prefix := "  " + label + " · "
	available := max(1, width-ansi.StringWidth(prefix))
	wrapped := wrapToWidth(manager.BriefMultiline(value, 1000), available)
	if len(wrapped) > 6 {
		wrapped = wrapped[:6]
		wrapped[5] = ansi.Truncate(wrapped[5], max(0, available-1), "") + "…"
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

const swarmInactiveWorkerPreview = 3

func (m Model) swarmLines(width int) []string {
	lines, _ := m.swarmLinesWithMoreRow(width)
	return lines
}

func (m Model) swarmLinesWithMoreRow(width int) ([]string, int) {
	if m.session == nil || m.session.swarm == nil || m.swarm.confirmation != nil {
		return nil, -1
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
	needsYou := m.swarm.view.BoardNeedsYou
	for _, task := range m.swarm.view.Tasks {
		if task.Status == manager.TaskBlocked && task.BlockedReason == "operator_required" {
			needsYou++
		}
	}
	if needsYou > 0 {
		hint += fmt.Sprintf(" · %d needs you", needsYou)
	}
	mode := ""
	if !m.session.swarmMode {
		mode = " · monitor only"
	}
	lines := []string{m.theme.ManagerWorker.Render(fmt.Sprintf("  ◈ Swarm · %d workers%s", len(workers), mode)) + m.theme.System.Render(hint)}
	active := make([]manager.WorkerView, 0, len(workers))
	inactive := make([]manager.WorkerView, 0, len(workers))
	for _, worker := range workers {
		if swarmWorkerInactive(worker) {
			inactive = append(inactive, worker)
			continue
		}
		active = append(active, worker)
	}
	for _, worker := range active {
		line := fmt.Sprintf("    %s · %s", manager.Brief(worker.Name, 32), swarmWorkerState(worker))
		lines = append(lines, m.theme.System.Render(line))
	}
	shownInactive := inactive
	if !m.swarm.mainWorkersExpanded && len(shownInactive) > swarmInactiveWorkerPreview {
		shownInactive = shownInactive[:swarmInactiveWorkerPreview]
	}
	for _, worker := range shownInactive {
		line := fmt.Sprintf("    %s · %s", manager.Brief(worker.Name, 32), swarmWorkerState(worker))
		lines = append(lines, m.theme.System.Render(line))
	}
	moreRow := -1
	if len(inactive) > swarmInactiveWorkerPreview {
		moreRow = len(lines)
		if m.swarm.mainWorkersExpanded {
			lines = append(lines, m.theme.System.Render("    … collapse inactive worker(s) · click to collapse"))
		} else {
			lines = append(lines, m.theme.System.Render(fmt.Sprintf("    … %d more worker(s) · click to view", len(inactive)-swarmInactiveWorkerPreview)))
		}
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], max(1, width), "…")
	}
	return lines, moreRow
}

func swarmWorkerInactive(worker manager.WorkerView) bool {
	switch worker.Status {
	case manager.WorkerStopped, manager.WorkerUnknown, manager.WorkerFailed, manager.WorkerDestroyed:
		return true
	default:
		return false
	}
}

func (m Model) swarmMainWorkersToggleRow(width int) int {
	if width <= 0 {
		width = 80
	}
	_, row := m.swarmLinesWithMoreRow(width)
	if row < 0 {
		return -1
	}
	height := m.height
	if height <= 0 {
		height = 24
	}
	before := transcriptHeight(height)
	if m.width > 0 && m.height > 0 {
		before = m.transcript.viewportHeight()
	}
	return before + row
}

// Both the main strip and the tree use this projection. An old progress step
// is never described as current activity after an attempt has settled.
func swarmWorkerState(worker manager.WorkerView) string {
	if worker.Stalled {
		state := "⚠ stalled"
		tool := worker.ActiveTool
		if tool == "" {
			tool = worker.LastTool
		}
		if tool != "" {
			state += " · " + manager.Brief(tool, 40)
		}
		if worker.StallFor > 0 {
			state += " · " + formatElapsed(worker.StallFor)
		}
		return state
	}
	taskStatus := worker.TaskStatus
	workerStatus := worker.Status
	terminalWorker := workerStatus == manager.WorkerUnknown || workerStatus == manager.WorkerStopped ||
		workerStatus == manager.WorkerFailed || workerStatus == manager.WorkerDestroyed
	if !terminalWorker && (workerStatus == manager.WorkerIdle || workerStatus == manager.WorkerReady) &&
		strings.EqualFold(strings.TrimSpace(worker.WorkerReason), manager.WorkerReasonStaleHeartbeat) {
		state := string(workerStatus) + " (heartbeat stale)"
		if worker.ProviderState == manager.ProviderNotReady {
			state += " · provider not ready"
		}
		return state
	}
	state := string(workerStatus)
	if taskStatus != "" {
		state = string(taskStatus)
	}
	if terminalWorker {
		if taskStatus != "" {
			state += " · worker " + string(workerStatus)
		}
		if reason := strings.TrimSpace(worker.WorkerReason); reason != "" {
			state += " (" + manager.Brief(reason, 80) + ")"
		}
	}
	if worker.ProviderState == manager.ProviderNotReady {
		state += " · provider not ready"
	} else if reason := manager.Brief(worker.Reason, 80); reason != "" && !(terminalWorker && swarmWorkerReasonDuplicates(reason, worker)) {
		state += " · " + reason
	} else if !terminalWorker && (taskStatus == manager.TaskRunning || taskStatus == manager.TaskDispatching) {
		step := worker.Step
		if step == "" && worker.ActiveTool != "" {
			step = "Running " + worker.ActiveTool
		}
		if step != "" {
			state += " · " + manager.Brief(step, 80)
			if worker.ToolElapsed >= time.Second {
				state += " · " + formatElapsed(worker.ToolElapsed)
			}
		}
	}
	return state
}

// swarmWorkerReasonDuplicates reports whether a task's BlockedReason merely
// repeats the worker status/reason already shown beside it. The common case is
// task reason "worker_stopped" on a stopped worker; displaying both made the
// row read "blocked · worker stopped · worker_stopped". Distinct task reasons
// such as operator_required are still kept.
func swarmWorkerReasonDuplicates(reason string, worker manager.WorkerView) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.ReplaceAll(s, "_", " ")
		return strings.Join(strings.Fields(s), " ")
	}
	r := norm(reason)
	if r == "" {
		return false
	}
	if r == "worker "+norm(string(worker.Status)) {
		return true
	}
	if wr := norm(worker.WorkerReason); wr != "" && r == wr {
		return true
	}
	return false
}

func cleanupWindowLabel(d time.Duration) string {
	if d <= 0 {
		return "disabled"
	}
	d = d.Round(time.Second)
	if d >= time.Hour {
		hours := int(d / time.Hour)
		mins := int((d % time.Hour) / time.Minute)
		if mins == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	if d >= time.Minute {
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		if secs == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}

func swarmCleanupSummary() string {
	opts := manager.DefaultWorkerSweepOptions()
	parts := make([]string, 0, 4)
	if opts.IdleAfter > 0 {
		parts = append(parts, "idle workers after "+cleanupWindowLabel(opts.IdleAfter))
	} else {
		parts = append(parts, "idle cleanup off")
	}
	if opts.TerminalRetention > 0 {
		parts = append(parts, "stopped/failed/unreachable records after "+cleanupWindowLabel(opts.TerminalRetention))
	} else {
		parts = append(parts, "stopped/failed/unreachable cleanup off")
	}
	parts = append(parts, "scheduled workers kept", "task history stays")
	return strings.Join(parts, " · ")
}

func swarmWorkerCleanupHint(worker manager.WorkerView) string {
	opts := manager.DefaultWorkerSweepOptions()
	switch worker.Status {
	case manager.WorkerStopped, manager.WorkerFailed, manager.WorkerDestroyed:
		if opts.TerminalRetention <= 0 {
			return "automatic cleanup is off; remove this worker when you no longer need it"
		}
		return "removed automatically after " + cleanupWindowLabel(opts.TerminalRetention) + "; task history stays"
	case manager.WorkerUnknown:
		if worker.WorkerReason == manager.WorkerReasonProcessExited || worker.WorkerReason == manager.WorkerReasonPaneMissing {
			if opts.TerminalRetention <= 0 {
				return "worker pane or process exited; automatic cleanup is off; remove this worker when no longer needed"
			}
			return "worker pane or process exited; removed automatically after " + cleanupWindowLabel(opts.TerminalRetention) + "; task history stays"
		}
		return "worker liveness is unconfirmed; the slot stays reserved until status resolves"
	case manager.WorkerReady, manager.WorkerIdle:
		if len(worker.Schedules) > 0 {
			return "protected while a worker schedule exists"
		}
		if opts.IdleAfter <= 0 {
			return "automatic idle cleanup is off"
		}
		return "kept for a " + cleanupWindowLabel(opts.IdleAfter) + " reuse window, then removed automatically; schedules protect it"
	default:
		return ""
	}
}

func effectivePlanStatus(view manager.WorkspaceView) manager.PlanStatus {
	status := view.PlanStatus
	if status.Source != "" || status.CurrentTaskID != "" || status.CurrentGoal != "" {
		return status
	}
	if len(view.Tasks) > 0 {
		return manager.PlanStatusFor(view.Tasks)
	}
	return status
}

func effectiveLivePlan(view manager.WorkspaceView, status manager.PlanStatus) manager.SwarmPlan {
	if view.LivePlan.Configured() {
		return view.LivePlan
	}
	if len(view.Tasks) == 0 {
		return view.LivePlan
	}
	workers := make([]manager.Worker, 0, len(view.Workers))
	for _, worker := range view.Workers {
		workers = append(workers, manager.Worker{ID: worker.ID, Name: worker.Name})
	}
	return manager.DeriveLivePlan(status, view.Tasks, workers)
}

func planOverviewGoal(status manager.PlanStatus, livePlan manager.SwarmPlan) string {
	if goal := strings.TrimSpace(status.CurrentGoal); goal != "" {
		return goal
	}
	if title := strings.TrimSpace(livePlan.Goal.Title); title != "" {
		return title
	}
	return "No plan set"
}

func (m Model) planStatusLines(status manager.PlanStatus) []string {
	if status.CurrentGoal != "" {
		text := "  Plan · live from tasks · current task"
		if status.CurrentTaskID != "" {
			text += " " + manager.Brief(status.CurrentTaskID, 40)
		}
		if status.CurrentTaskStatus != "" {
			text += " (" + string(status.CurrentTaskStatus) + ")"
		}
		return []string{m.theme.System.Render(text)}
	}
	return []string{m.theme.System.Render("  Plan · live from tasks · no tasks yet")}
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
	if m.swarmTabID() == "board" {
		return m.swarmBoardView(width)
	}
	return m.swarmOverviewView(width)
}

// swarmWorkersSectionLines renders the Coordinator tree, worker rows and the
// selected worker's details inside Overview. Workers used to be a separate
// board; folding them in keeps the important live state above the task ledger
// and removes the duplicate global usage/cleanup lines.
func (m Model) swarmWorkersSectionLines(width int) []string {
	lines := []string{
		m.theme.Accent.Render(fmt.Sprintf("  Workers · %d", len(m.swarm.view.Workers))),
		m.theme.Accent.Render("    ◉ Coordinator") + m.theme.System.Render("  ·  current session"),
	}
	if len(m.swarm.view.Workers) == 0 {
		lines = append(lines, m.theme.System.Render("    └─ No workers yet. Ask the coordinator to delegate independent work."))
	}
	for _, worker := range m.swarm.view.Workers {
		marker := "    ├─"
		if worker.ID == m.swarm.selected {
			marker = "  › ├─"
		}
		label := fmt.Sprintf("%s %s  ·  %s", marker, manager.Brief(worker.Name, 40), swarmWorkerState(worker))
		if worker.TotalUsage.Responses > 0 {
			label += " · " + delegatedTokenUsage(worker.TotalUsage)
		}
		if worker.Stalled {
			lines = append(lines, m.theme.Warn.Render(label))
		} else {
			lines = append(lines, m.theme.ManagerWorker.Render(label))
		}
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
		workspace := ""
		if worker.WorkspaceMode == manager.WorkspaceModeWorktree {
			workspace = "worktree · " + manager.Brief(worker.WorktreeBranch, 80) + " · " + manager.Brief(worker.Worktree, 220)
		}
		usage := delegatedTokenUsage(worker.TotalUsage) + " (all recorded attempts)"
		if worker.TotalUsage.Responses > 0 && (worker.TotalUsage.CacheReadTokens > 0 || worker.TotalUsage.CacheWriteTokens > 0) {
			usage += fmt.Sprintf(" · cache read %s / write %s", compactTokenCount(worker.TotalUsage.CacheReadTokens), compactTokenCount(worker.TotalUsage.CacheWriteTokens))
		}
		contextUsage := ""
		if worker.Usage.ContextWindow > 0 {
			contextUsage = fmt.Sprintf("~%s / %s", compactTokenCount(worker.Usage.ContextTokens), compactTokenCount(worker.Usage.ContextWindow))
		}
		activeTool := ""
		if worker.ActiveTool != "" {
			activeTool = worker.ActiveTool
			if worker.ToolElapsed >= time.Second {
				activeTool += " · " + formatElapsed(worker.ToolElapsed)
			}
		}
		lastProgress := ""
		if !worker.LastProgressAt.IsZero() {
			lastProgress = worker.LastProgressAt.Format(time.RFC3339)
		}
		for _, item := range []struct{ label, value string }{
			{"Task", worker.Goal}, {"Route", route}, {"Workspace", workspace}, {"Tokens", usage}, {"Context estimate", contextUsage}, {"Last activity", worker.Step}, {"Active tool", activeTool}, {"Last tool", worker.LastTool}, {"Stalled", worker.StallReason}, {"Last progress", lastProgress},
			{"Cleanup", swarmWorkerCleanupHint(worker)},
			{"Latest output", worker.OutputTail}, {"Blocked", worker.Reason},
			{"Provider issue", worker.ProviderIssue}, {"Question", worker.Question},
		} {
			if item.value != "" {
				if item.label == "Blocked" && swarmWorkerReasonDuplicates(item.value, worker) {
					continue
				}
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
	return lines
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

func swarmStatusGlyph(status manager.TaskStatus) string {
	switch status {
	case manager.TaskDone:
		return "✓"
	case manager.TaskRunning, manager.TaskDispatching:
		return "●"
	case manager.TaskReview:
		return "◇"
	case manager.TaskBlocked:
		return "!"
	case manager.TaskFailed:
		return "✗"
	case manager.TaskChangesRequested:
		return "~"
	case manager.TaskDismissed:
		return "–"
	case manager.TaskQueued:
		return "○"
	default:
		return "·"
	}
}

func (m Model) swarmHeader(title string) string {
	return m.theme.ManagerWorker.Render("  ◈ Swarm") + m.theme.System.Render("  ·  "+title)
}

func (m Model) swarmTabBar(hint string) string {
	tabs := []struct{ id, label string }{
		{"overview", "Overview"},
		{"board", "Board"},
	}
	current := m.swarmTabID()
	parts := make([]string, 0, len(tabs))
	for _, tab := range tabs {
		if tab.id == current {
			parts = append(parts, m.theme.Accent.Bold(true).Render(tab.label))
		} else {
			parts = append(parts, m.theme.System.Render(tab.label))
		}
	}
	bar := "  " + strings.Join(parts, m.theme.System.Render(" · ")) + m.theme.System.Render(" · Tab switch")
	if hint != "" {
		bar += m.theme.System.Render(" · " + hint)
	}
	return bar
}

func swarmProgressLine(view manager.WorkspaceView) string {
	done, queued, running, review, blocked, failed, changes, dismissed := 0, 0, 0, 0, 0, 0, 0, 0
	stalled := 0
	for _, task := range view.Tasks {
		switch task.Status {
		case manager.TaskDone:
			done++
		case manager.TaskQueued:
			queued++
		case manager.TaskRunning, manager.TaskDispatching:
			running++
		case manager.TaskReview:
			review++
		case manager.TaskBlocked:
			blocked++
		case manager.TaskFailed:
			failed++
		case manager.TaskChangesRequested:
			changes++
		case manager.TaskDismissed:
			dismissed++
		}
	}
	for _, worker := range view.Workers {
		if worker.Stalled {
			stalled++
		}
	}
	parts := []string{fmt.Sprintf("%d done / %d tasks", done, len(view.Tasks))}
	for _, item := range []struct {
		n    int
		word string
	}{
		{queued, "queued"}, {running, "running"}, {stalled, "stalled"},
		{review, "review"}, {blocked, "blocked"}, {failed, "failed"},
		{changes, "changes"}, {dismissed, "dismissed"},
	} {
		if item.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", item.n, item.word))
		}
	}
	return "  Progress · " + strings.Join(parts, " · ")
}

func wrapPlainWords(text string, width int) []string {
	width = max(1, width)
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{""}
	}
	lines := make([]string, 0, max(1, len(words)/4))
	current, currentWidth := "", 0
	for _, word := range words {
		wordWidth := ansi.StringWidth(word)
		if current != "" {
			if currentWidth+1+wordWidth <= width {
				current += " " + word
				currentWidth += 1 + wordWidth
				continue
			}
			lines = append(lines, current)
			current, currentWidth = "", 0
		}
		if wordWidth <= width {
			current, currentWidth = word, wordWidth
			continue
		}
		chunks := wrapToWidth(word, width)
		if len(chunks) > 1 {
			lines = append(lines, chunks[:len(chunks)-1]...)
		}
		if len(chunks) > 0 {
			current = chunks[len(chunks)-1]
			currentWidth = ansi.StringWidth(current)
		}
	}
	if current != "" || len(lines) == 0 {
		lines = append(lines, current)
	}
	return lines
}

// swarmGoalLines renders the full Goal text without truncating it. The first
// line keeps the accent label; continuation lines use the same content column
// so long goals wrap naturally at the panel width. Wrapping prefers word
// boundaries and falls back to display-width chunks for an oversized word.
func (m Model) swarmGoalLines(title string, width int) []string {
	// Brief normalizes control characters and whitespace; passing the original
	// rune count as the limit keeps the complete text and adds no ellipsis.
	title = manager.Brief(title, len([]rune(title)))
	if title == "" {
		title = "No plan set"
	}
	prefix := "  Goal · "
	width = max(1, width)
	contentWidth := width - ansi.StringWidth(prefix)
	if contentWidth < 1 {
		lines := []string{m.theme.Accent.Render("  Goal ·")}
		for _, chunk := range wrapPlainWords(title, width) {
			lines = append(lines, chunk)
		}
		return lines
	}
	chunks := wrapPlainWords(title, contentWidth)
	if len(chunks) == 0 {
		chunks = []string{""}
	}
	indent := strings.Repeat(" ", ansi.StringWidth(prefix))
	lines := make([]string, 0, len(chunks))
	for i, chunk := range chunks {
		if i == 0 {
			lines = append(lines, m.theme.Accent.Render(prefix)+chunk)
			continue
		}
		lines = append(lines, indent+chunk)
	}
	return lines
}

func (m Model) swarmOverviewView(width int) string {
	view := m.swarm.view
	lines := []string{
		m.swarmHeader("Overview"),
		m.swarmTabBar("Esc/F7 close · ↑/↓ worker · a/x review"),
	}
	status := effectivePlanStatus(view)
	livePlan := effectiveLivePlan(view, status)
	title := planOverviewGoal(status, livePlan)
	lines = append(lines, m.swarmGoalLines(title, width)...)
	lines = append(lines, m.planStatusLines(status)...)
	lines = append(lines, m.theme.System.Render(swarmProgressLine(view)))
	needs := view.BoardNeedsYou
	for _, task := range view.Tasks {
		if task.Status == manager.TaskBlocked && task.BlockedReason == "operator_required" {
			needs++
		}
	}
	if needs > 0 {
		lines = append(lines, m.theme.Warn.Render(fmt.Sprintf("  Needs you · %d item(s) · operator decision or @you board mention", needs)))
	}
	lines = append(lines, m.swarmWorkersSectionLines(width)...)
	appendThreads := func(threads []manager.SwarmPlanThread, label string) {
		if len(threads) == 0 {
			return
		}
		lines = append(lines, m.theme.Accent.Render(label))
		for _, thread := range threads {
			if m.height > 0 && len(lines) >= m.height-3 {
				break
			}
			text := thread.ID + " · " + thread.Title
			if thread.Goal != "" {
				text += " · " + thread.Goal
			}
			if len(thread.Tasks) > 0 {
				text += " [" + strings.Join(thread.Tasks, ", ") + "]"
			}
			lines = append(lines, m.theme.System.Render("    "+manager.Brief(text, 300)))
		}
	}
	// Tasks below is the canonical list; showing the live projection here
	// would duplicate the same task rows.
	appendThreads(livePlan.Threads, "  Threads · live from tasks")
	if len(view.Tasks) > 0 {
		lines = append(lines, m.theme.Accent.Render(fmt.Sprintf("  Tasks · %d", len(view.Tasks))))
		tasks := view.Tasks
		maxVisible := 12
		if m.height > 0 {
			room := m.height - 2 - len(lines)
			if room < 1 {
				room = 1
			}
			if maxVisible > room {
				maxVisible = room
			}
		}
		showToggle := len(tasks) > maxVisible
		if showToggle {
			if m.swarm.overviewTasksExpanded {
				lines = append(lines, m.theme.System.Render("    … collapse earlier task(s) · click to collapse"))
			} else {
				hidden := len(tasks) - maxVisible
				lines = append(lines, m.theme.System.Render(fmt.Sprintf("    … %d more task(s) · click to view", hidden)))
				tasks = tasks[hidden:]
			}
		}
		for i, task := range tasks {
			if !m.swarm.overviewTasksExpanded && i >= maxVisible {
				break
			}
			if m.height > 0 && len(lines) >= m.height-2 {
				break
			}
			line := fmt.Sprintf("    %s %s · %s · %s", swarmStatusGlyph(task.Status), manager.Brief(task.ID, 36), manager.Brief(task.Goal, 150), task.Status)
			lines = append(lines, m.theme.System.Render(line))
		}
	}
	lines = append(lines, m.theme.System.Render("  Usage · "+delegatedTokenUsage(view.TotalUsage)))
	if hint := swarmCleanupSummary(); hint != "" {
		lines = append(lines, m.theme.System.Render("  Auto-cleanup · "+hint))
	}
	if m.swarm.watchdogNotice != "" {
		lines = append(lines, m.theme.Warn.Render("  Watchdog · "+manager.Brief(m.swarm.watchdogNotice, 360)))
	}
	if m.swarm.issue != "" {
		lines = append(lines, m.theme.Warn.Render("  "+m.swarm.issue))
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], max(1, width), "…")
	}
	if m.height > 0 && len(lines) > m.height {
		lines = lines[:m.height]
	}
	return strings.Join(lines, "\n")
}

func (m Model) swarmOverviewTaskToggleRow(width int) int {
	if m.swarmTabID() != "overview" {
		return -1
	}
	for i, line := range strings.Split(m.swarmOverviewView(max(1, width)), "\n") {
		plain := ansi.Strip(line)
		if strings.Contains(plain, "more task(s) · click to view") || strings.Contains(plain, "collapse earlier task(s) · click to collapse") {
			return i
		}
	}
	return -1
}

func boardPostMentions(post manager.BoardPost, name string) bool {
	for _, mention := range post.Mentions {
		if strings.EqualFold(mention, name) {
			return true
		}
	}
	return false
}

func boardDraftTail(draft string, maxWidth int) (string, int) {
	if maxWidth <= 0 {
		return "", 0
	}
	if ansi.StringWidth(draft) <= maxWidth {
		return draft, ansi.StringWidth(draft)
	}
	const ellipsis = "…"
	runes := []rune(draft)
	used := ansi.StringWidth(ellipsis)
	start := len(runes)
	for start > 0 {
		width := ansi.StringWidth(string(runes[start-1]))
		if used+width > maxWidth {
			break
		}
		start--
		used += width
	}
	return ellipsis + string(runes[start:]), used
}

func (m Model) swarmBoardReserveRows() int {
	reserve := 4 // header + tab bar + filter bar + bottom input/help
	if m.swarm.boardPosting || m.swarm.boardSubmitting {
		reserve++
	}
	if m.swarm.issue != "" {
		reserve++
	}
	if m.swarm.watchdogNotice != "" {
		reserve++
	}
	if m.swarm.view.BoardNeedsYou > 0 {
		reserve++
	}
	return reserve
}

func (m Model) swarmBoardMaxRows() int {
	maxRows := 20
	if m.height > 0 {
		maxRows = max(0, m.height-m.swarmBoardReserveRows())
	}
	return maxRows
}

type renderedBoardPost struct {
	post      manager.BoardPost
	lines     []string
	collapsed bool
	hidden    int
}

type renderedBoardGroup struct {
	key    string
	header []string
	posts  []renderedBoardPost
}

const (
	swarmBoardCollapsedLines = 6
	swarmBoardFilterAll      = ""
	swarmBoardFilterCurrent  = "current"
	swarmBoardFilterGeneral  = "general"
)

func normalizedSwarmBoardFilter(value string) string {
	switch value {
	case swarmBoardFilterCurrent, swarmBoardFilterGeneral:
		return value
	default:
		return swarmBoardFilterAll
	}
}

func nextSwarmBoardFilter(value string) string {
	switch normalizedSwarmBoardFilter(value) {
	case swarmBoardFilterAll:
		return swarmBoardFilterCurrent
	case swarmBoardFilterCurrent:
		return swarmBoardFilterGeneral
	default:
		return swarmBoardFilterAll
	}
}

func (m Model) swarmBoardFilterValue() string {
	return normalizedSwarmBoardFilter(m.swarm.boardFilter)
}

func (m Model) swarmBoardCurrentBigTaskID() string {
	status := effectivePlanStatus(m.swarm.view)
	if status.CurrentTaskID == "" {
		return ""
	}
	return manager.BigTaskIDForTask(status.CurrentTaskID, m.swarm.view.Tasks)
}

type boardViewBigTask struct {
	goal         string
	tasks        int
	done         int
	firstCreated time.Time
	firstID      string
}

func (m Model) swarmBoardBigTaskSummaries() map[string]boardViewBigTask {
	tasks := m.swarm.view.Tasks
	out := make(map[string]boardViewBigTask, len(tasks))
	for _, task := range tasks {
		key := manager.BigTaskIDForTask(task.ID, tasks)
		if key == "" {
			continue
		}
		info := out[key]
		info.tasks++
		if task.Status == manager.TaskDone {
			info.done++
		}
		goal := strings.TrimSpace(task.BigTaskGoal)
		if goal == "" {
			goal = strings.TrimSpace(task.Goal)
		}
		if info.firstID == "" || task.CreatedAt.Before(info.firstCreated) ||
			(task.CreatedAt.Equal(info.firstCreated) && task.ID < info.firstID) {
			info.firstCreated, info.firstID, info.goal = task.CreatedAt, task.ID, goal
		}
		out[key] = info
	}
	return out
}

func (m Model) swarmBoardRenderedPosts(width int) []renderedBoardPost {
	var rendered []renderedBoardPost
	for _, group := range m.swarmBoardRenderedGroups(width) {
		rendered = append(rendered, group.posts...)
	}
	return rendered
}

func (m Model) swarmBoardRenderedGroups(width int) []renderedBoardGroup {
	width = max(1, width)
	posts := append([]manager.BoardPost(nil), m.swarm.view.Board...)
	if len(posts) == 0 {
		return nil
	}
	sort.SliceStable(posts, func(i, j int) bool { return posts[i].Seq < posts[j].Seq })
	byKey := make(map[string]*renderedBoardGroup, 4)
	keys := make([]string, 0, 4)
	for _, post := range posts {
		key := manager.BoardPostBigTaskKey(post)
		group := byKey[key]
		if group == nil {
			group = &renderedBoardGroup{key: key}
			byKey[key] = group
			keys = append(keys, key)
		}
		group.posts = append(group.posts, m.swarmBoardRenderedPost(post, width))
	}
	summaries := m.swarmBoardBigTaskSummaries()
	var general *renderedBoardGroup
	bigGroups := make([]renderedBoardGroup, 0, len(keys))
	for _, key := range keys {
		group := byKey[key]
		group.header = m.swarmBoardGroupHeader(*group, summaries, width)
		if key == "" {
			general = group
			continue
		}
		bigGroups = append(bigGroups, *group)
	}
	// Keep timeline scrollback conventional for big tasks: older activity above,
	// newest activity at the bottom (so scroll=0 shows the latest work). General
	// is detached from this ordering and rendered as its own fixed section.
	sort.SliceStable(bigGroups, func(i, j int) bool {
		li, lj := swarmBoardGroupLastSeq(bigGroups[i]), swarmBoardGroupLastSeq(bigGroups[j])
		if li != lj {
			return li < lj
		}
		return bigGroups[i].key < bigGroups[j].key
	})
	switch m.swarmBoardFilterValue() {
	case swarmBoardFilterGeneral:
		if general != nil {
			return []renderedBoardGroup{*general}
		}
		return nil
	case swarmBoardFilterCurrent:
		current := m.swarmBoardCurrentBigTaskID()
		if current == "" {
			return nil
		}
		for _, group := range bigGroups {
			if group.key == current {
				return []renderedBoardGroup{group}
			}
		}
		return nil
	default:
		groups := make([]renderedBoardGroup, 0, len(bigGroups)+1)
		if general != nil {
			groups = append(groups, *general)
		}
		groups = append(groups, bigGroups...)
		return groups
	}
}

func swarmBoardGroupLastSeq(group renderedBoardGroup) uint64 {
	var last uint64
	for _, post := range group.posts {
		if post.post.Seq > last {
			last = post.post.Seq
		}
	}
	return last
}

func (m Model) swarmBoardGroupHeader(group renderedBoardGroup, summaries map[string]boardViewBigTask, width int) []string {
	width = max(1, width)
	if group.key == "" {
		lines := []string{m.theme.Accent.Render("▾ Swarm / General")}
		for _, chunk := range wrapPlainWords(fmt.Sprintf("%d post(s)", len(group.posts)), max(1, width-2)) {
			lines = append(lines, m.theme.System.Render("  "+chunk))
		}
		return lines
	}
	title := ""
	metaParts := []string{group.key}
	if summary, ok := summaries[group.key]; ok && summary.tasks > 0 {
		title = strings.TrimSpace(summary.goal)
		metaParts = append(metaParts, fmt.Sprintf("%d task(s)", summary.tasks), fmt.Sprintf("%d done", summary.done))
	} else {
		metaParts = append(metaParts, fmt.Sprintf("%d post(s)", len(group.posts)))
	}
	if title == "" {
		for _, post := range group.posts {
			if snapshot := strings.TrimSpace(post.post.BigTaskGoalSnapshot); snapshot != "" {
				title = snapshot
				break
			}
		}
	}
	if title == "" {
		for _, post := range group.posts {
			if snapshot := strings.TrimSpace(post.post.TaskGoalSnapshot); snapshot != "" {
				title = snapshot
				break
			}
		}
	}
	if title == "" {
		title = "Big task " + manager.Brief(group.key, 44)
	}
	title = manager.Brief(title, len([]rune(title)))
	titleChunks := wrapPlainWords(title, max(1, width-2))
	if len(titleChunks) == 0 {
		titleChunks = []string{"Big task"}
	}
	lines := make([]string, 0, len(titleChunks)+3)
	for i, chunk := range titleChunks {
		if i == 0 {
			lines = append(lines, m.theme.Accent.Render("▾ ")+chunk)
		} else {
			lines = append(lines, "  "+chunk)
		}
	}
	for _, chunk := range wrapPlainWords(strings.Join(metaParts, " · "), max(1, width-2)) {
		lines = append(lines, m.theme.System.Render("  "+chunk))
	}
	return lines
}

func (m Model) swarmBoardRenderedPost(post manager.BoardPost, width int) renderedBoardPost {
	selected := post.Seq != 0 && m.swarm.boardSelectedSeq == post.Seq
	seqPrefix := fmt.Sprintf("  #%d ", post.Seq)
	prefix := "  "
	if selected {
		seqPrefix = fmt.Sprintf("▸ #%d ", post.Seq)
		prefix = "▸ "
	}
	plain := prefix + manager.BoardPostLine(post, 0)
	bodyStyle := m.theme.Assistant
	if post.Kind == "watchdog" || boardPostMentions(post, "you") {
		bodyStyle = m.theme.Warn
	}
	seqStyle := m.theme.ToolBody
	if selected {
		seqStyle = m.theme.Accent.Bold(true)
	}
	styled := plain
	switch {
	case strings.HasPrefix(plain, seqPrefix+post.Author):
		rest := plain[len(seqPrefix+post.Author):]
		styled = seqStyle.Render(seqPrefix) +
			m.theme.BoardAuthor(post.Author, post.Kind).Render(post.Author) +
			bodyStyle.Render(rest)
	case strings.HasPrefix(plain, seqPrefix):
		styled = seqStyle.Render(seqPrefix) +
			m.theme.BoardAuthor(post.Author, post.Kind).Render(plain[len(seqPrefix):])
	}
	wrapped := wrapToWidth(styled, max(20, width))
	total := len(wrapped)
	expanded := m.swarm.boardExpanded[post.Seq]
	collapsed := total > swarmBoardCollapsedLines && !expanded
	hidden := 0
	if collapsed {
		hidden = total - swarmBoardCollapsedLines
		wrapped = wrapped[:swarmBoardCollapsedLines]
	}
	if total > swarmBoardCollapsedLines {
		footer := fmt.Sprintf("    e expand #%d · %d more line(s)", post.Seq, total-swarmBoardCollapsedLines)
		if expanded {
			footer = fmt.Sprintf("    e collapse #%d", post.Seq)
		}
		wrapped = append(wrapped, ansi.Truncate(m.theme.System.Render(footer), width, "…"))
	}
	return renderedBoardPost{post: post, lines: wrapped, collapsed: collapsed, hidden: hidden}
}

func (m Model) swarmBoardPostLines(width int) []string {
	groups := m.swarmBoardRenderedGroups(width)
	if len(groups) == 0 {
		message := "  No board posts yet. The coordinator can post with swarm board_post; press p to post as you."
		switch m.swarmBoardFilterValue() {
		case swarmBoardFilterCurrent:
			message = "  No board posts for the current big task."
		case swarmBoardFilterGeneral:
			message = "  No posts in Swarm / General."
		}
		return []string{m.theme.System.Render(message)}
	}
	var boardLines []string
	for _, group := range groups {
		boardLines = append(boardLines, group.header...)
		for _, post := range group.posts {
			boardLines = append(boardLines, post.lines...)
		}
	}
	return boardLines
}

func (m Model) swarmBoardVisiblePosts(width int) []manager.BoardPost {
	maxRows := m.swarmBoardMaxRows()
	if maxRows <= 0 {
		return nil
	}
	rendered := m.swarmBoardRenderedGroups(width)
	if len(rendered) == 0 {
		return nil
	}
	total := 0
	for _, group := range rendered {
		total += len(group.header)
		for _, post := range group.posts {
			total += len(post.lines)
		}
	}
	start, end := 0, total
	if total > maxRows {
		scroll := max(0, min(m.swarm.boardScroll, total-maxRows))
		end = total - scroll
		start = max(0, end-maxRows)
	}
	var visible []manager.BoardPost
	pos := 0
	for _, group := range rendered {
		pos += len(group.header)
		for _, post := range group.posts {
			next := pos + len(post.lines)
			if next > start && pos < end {
				visible = append(visible, post.post)
			}
			pos = next
		}
	}
	return visible
}

func (m Model) swarmBoardPostSeqs(width int) []uint64 {
	var seqs []uint64
	for _, group := range m.swarmBoardRenderedGroups(width) {
		for _, post := range group.posts {
			if post.post.Seq != 0 {
				seqs = append(seqs, post.post.Seq)
			}
		}
	}
	return seqs
}

func (m *Model) selectSwarmBoardPost(width, delta int) {
	seqs := m.swarmBoardPostSeqs(width)
	if len(seqs) == 0 {
		m.swarm.boardSelectedSeq = 0
		return
	}
	idx := -1
	for i, seq := range seqs {
		if seq == m.swarm.boardSelectedSeq {
			idx = i
			break
		}
	}
	if idx < 0 {
		idx = len(seqs) - 1
	} else {
		idx = max(0, min(len(seqs)-1, idx+delta))
	}
	m.swarm.boardSelectedSeq = seqs[idx]
}

func (m *Model) toggleSwarmBoardExpand(width int) {
	seqs := m.swarmBoardPostSeqs(width)
	if len(seqs) == 0 {
		m.swarm.boardSelectedSeq = 0
		return
	}
	found := false
	for _, seq := range seqs {
		if seq == m.swarm.boardSelectedSeq {
			found = true
			break
		}
	}
	if !found {
		m.swarm.boardSelectedSeq = seqs[len(seqs)-1]
	}
	if m.swarm.boardExpanded == nil {
		m.swarm.boardExpanded = map[uint64]bool{}
	}
	seq := m.swarm.boardSelectedSeq
	if m.swarm.boardExpanded[seq] {
		delete(m.swarm.boardExpanded, seq)
	} else {
		m.swarm.boardExpanded[seq] = true
	}
}

func (m Model) swarmBoardScrollLimit(width int) int {
	maxRows := m.swarmBoardMaxRows()
	if maxRows <= 0 {
		return 0
	}
	return max(0, len(m.swarmBoardPostLines(max(1, width)))-maxRows)
}

func (m Model) swarmBoardPostTargetLabel() string {
	if m.swarm.boardTargetGeneral {
		return "Swarm / General"
	}
	status := effectivePlanStatus(m.swarm.view)
	if status.CurrentTaskID == "" {
		return "Swarm / General"
	}
	label := "task " + manager.Brief(status.CurrentTaskID, 36)
	if goal := strings.TrimSpace(status.CurrentGoal); goal != "" {
		label += " · " + manager.Brief(goal, 60)
	}
	return label
}

func (m Model) swarmBoardFilterBar() string {
	current := m.swarmBoardFilterValue()
	options := []struct{ value, label string }{
		{swarmBoardFilterAll, "All"},
		{swarmBoardFilterCurrent, "Current big task"},
		{swarmBoardFilterGeneral, "General"},
	}
	parts := make([]string, 0, len(options))
	for _, option := range options {
		if option.value == current {
			parts = append(parts, m.theme.Accent.Bold(true).Render(option.label))
		} else {
			parts = append(parts, m.theme.System.Render(option.label))
		}
	}
	return "  Filter · " + strings.Join(parts, m.theme.System.Render(" · ")) + m.theme.System.Render(" · f switch")
}

func (m Model) swarmBoardLayout(width int) ([]string, int, int, bool) {
	width = max(1, width)
	lines := []string{
		m.swarmHeader("Board"),
		m.swarmTabBar("p post as you · ↑/↓ scroll · ←/→ select · e expand · f filter · b earlier · Home/End · Esc/F7 close"),
		m.swarmBoardFilterBar(),
	}
	if m.swarm.view.BoardNeedsYou > 0 {
		lines = append(lines, m.theme.Warn.Render(fmt.Sprintf("  Needs you · %d unread @you mention(s)", m.swarm.view.BoardNeedsYou)))
	}
	maxRows := m.swarmBoardMaxRows()
	boardLines := m.swarmBoardPostLines(width)
	if maxRows <= 0 {
		boardLines = nil
	} else if len(boardLines) > maxRows {
		scroll := max(0, min(m.swarm.boardScroll, len(boardLines)-maxRows))
		end := len(boardLines) - scroll
		start := max(0, end-maxRows)
		boardLines = boardLines[start:end]
	}
	lines = append(lines, boardLines...)
	inputRow, inputCol := -1, 0
	if m.swarm.boardPosting || m.swarm.boardSubmitting {
		target := "  To · " + m.swarmBoardPostTargetLabel()
		if !m.swarm.boardSubmitting {
			target += " · Ctrl+G target"
		}
		lines = append(lines, m.theme.System.Render(target))
		prefix := "  You › "
		available := max(1, width-ansi.StringWidth(prefix)-1)
		visibleDraft, draftWidth := boardDraftTail(m.swarm.boardDraft, available)
		inputRow = len(lines)
		inputCol = min(max(0, width-1), ansi.StringWidth(prefix)+draftWidth)
		if m.swarm.boardSubmitting {
			lines = append(lines, m.theme.Accent.Render(prefix+visibleDraft)+m.theme.System.Render("  Posting…"))
		} else {
			lines = append(lines, m.theme.Accent.Render(prefix+visibleDraft+"▏")+m.theme.System.Render("  Enter post · Esc cancel"))
		}
	} else {
		lines = append(lines, m.theme.System.Render("  p post as you · @name mention · #seq reference · ↑/↓ history · e expand · f filter"))
	}
	if m.swarm.issue != "" {
		lines = append(lines, m.theme.Warn.Render("  "+m.swarm.issue))
	}
	if m.swarm.watchdogNotice != "" {
		lines = append(lines, m.theme.Warn.Render("  Watchdog · "+manager.Brief(m.swarm.watchdogNotice, 360)))
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], width, "…")
	}
	if m.height > 0 && len(lines) > m.height {
		lines = lines[:m.height]
	}
	ok := inputRow >= 0 && inputRow < len(lines)
	if ok {
		inputCol = max(0, min(inputCol, max(0, width-1)))
	}
	return lines, inputRow, inputCol, ok
}

func (m Model) swarmBoardView(width int) string {
	lines, _, _, _ := m.swarmBoardLayout(width)
	return strings.Join(lines, "\n")
}

func (m Model) swarmBoardCursor(width int) *tea.Cursor {
	if !m.swarm.boardPosting || m.swarm.tab != "board" {
		return nil
	}
	lines, row, col, ok := m.swarmBoardLayout(max(1, width))
	if !ok || row < 0 || row >= len(lines) {
		return nil
	}
	cur := tea.NewCursor(col, row)
	if cur.Position.Y >= 0 && (m.height <= 0 || cur.Position.Y < m.height) {
		return cur
	}
	return nil
}
