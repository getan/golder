package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/manager"
)

type ManagerOptions struct {
	Core         *manager.Manager
	Project      string // canonical root shared by the manager's local tools and gates
	Context      context.Context
	Review       func(context.Context, manager.ReviewInput) (string, error)
	MetadataOnly bool
}

type managerPanel struct {
	view                                  manager.WorkspaceView
	selected                              int
	focused, details, reviewing, disabled bool
	seen                                  map[string]bool
	refreshFailed                         bool
	lastScan                              time.Time
	reviewRetryAt                         time.Time
}

type managerRefreshMsg struct {
	view    manager.WorkspaceView
	err     error
	scanned bool
}

type managerReviewMsg struct {
	input manager.ReviewInput
	text  string
	err   error
	key   string
}

func managerRefresh(opts *ManagerOptions, scan bool) tea.Cmd {
	return func() tea.Msg {
		ctx := opts.Context
		if ctx == nil {
			ctx = context.Background()
		}
		if !scan {
			tick := time.NewTimer(time.Second)
			defer tick.Stop()
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var err error
		if scan {
			err = opts.Core.SyncRegistry(ctx)
		}
		_, syncErr := opts.Core.SyncPending(ctx)
		return managerRefreshMsg{opts.Core.View(time.Now()), errors.Join(err, syncErr), scan}
	}
}

func (m Model) updateManager(msg managerRefreshMsg) (tea.Model, tea.Cmd) {
	opts := m.opts.Manager
	if opts == nil {
		return m, nil
	}
	p := &m.managerPanel
	var selected string
	if p.selected < len(p.view.Workers) {
		selected = p.view.Workers[p.selected].ID
	}
	p.view, p.refreshFailed = msg.view, msg.err != nil
	if msg.scanned {
		p.lastScan = time.Now()
	}
	p.selected = min(p.selected, max(0, len(p.view.Workers)-1))
	for i, row := range p.view.Workers {
		if row.ID == selected {
			p.selected = i
			break
		}
	}
	// Reconcile the persisted projection instead of relying on delivery of every
	// wake notification; an event lost during restart must not hide a review.
	next := managerRefresh(opts, time.Since(p.lastScan) >= 5*time.Second)
	var review tea.Cmd
	if opts.Review != nil && !p.disabled && !m.running && !m.pendingTrust && !m.approval.active && !p.reviewing && !time.Now().Before(p.reviewRetryAt) {
		if p.seen == nil {
			p.seen = make(map[string]bool)
		}
		for _, id := range msg.view.Attention {
			input, ok := opts.Core.ReviewInput(id, opts.MetadataOnly)
			if !ok {
				continue
			}
			task, ok := opts.Core.Task(id)
			if !ok {
				continue
			}
			key := fmt.Sprintf("%s/%d/%s", id, input.Attempt, manager.TaskStateKey(task))
			if p.seen[key] || task.RecommendedAttempt == input.Attempt && task.RecommendedState == manager.TaskStateKey(task) {
				continue
			}
			p.seen[key], p.reviewing = true, true
			review = func() tea.Msg {
				ctx := opts.Context
				if ctx == nil {
					ctx = context.Background()
				}
				text, err := opts.Review(ctx, input)
				return managerReviewMsg{input: input, text: manager.Brief(text, 1200), err: err, key: key}
			}
			break
		}
	}
	m.relayout()
	return m, tea.Batch(next, review)
}

func (m *Model) managerKey(key string) bool {
	p := &m.managerPanel
	switch key {
	case "f6":
		p.focused = !p.focused
		return true
	case "f7":
		if m.opts.Manager.Review != nil {
			p.disabled = !p.disabled
		}
		return true
	}
	if !p.focused {
		return false
	}
	switch key {
	case "up":
		p.selected = max(0, p.selected-1)
	case "down":
		p.selected = min(max(0, len(p.view.Workers)-1), p.selected+1)
	case "enter":
		p.details = !p.details
	case "esc":
		p.focused, p.details = false, false
	default:
		return false
	}
	return true
}

func (m Model) managerLines(width int) []string {
	if m.opts.Manager == nil || m.height < 12 {
		return nil
	}
	p := m.managerPanel
	mode := "auto off"
	if m.opts.Manager.Review != nil && !p.disabled {
		mode = "auto on"
	}
	if p.reviewing {
		mode = "reviewing"
	}
	if p.refreshFailed {
		mode += " · partial refresh"
	}
	lines := []string{fmt.Sprintf("Manager · %d workers · %d need attention · %s · F6 overview / F7 auto", len(p.view.Workers), len(p.view.Attention), mode)}
	if len(p.view.Workers) == 0 {
		lines = append(lines, "No workers discovered")
		return lines
	}
	if !p.focused {
		selected := min(p.selected, len(p.view.Workers)-1)
		lines = append(lines, managerCompactWorkerLine(p.view.Workers[selected]))
	} else {
		rows := min(4, max(1, m.height/6))
		start := max(0, p.selected-rows+1)
		end := min(len(p.view.Workers), start+rows)
		for i := start; i < end; i++ {
			r := p.view.Workers[i]
			marker := "  "
			if i == p.selected {
				marker = "> "
			}
			lines = append(lines, fmt.Sprintf("%s%s  %s  %s", marker, managerWorkerName(r), managerWorkerState(r), r.Goal))
		}
	}
	if p.details && p.selected < len(p.view.Workers) {
		r := p.view.Workers[p.selected]
		lines = append(lines, fmt.Sprintf("%s · %s · %d files · %d tokens · %s · dispatchable=%t", r.Step, r.LastTool, r.Files, r.Tokens, r.Tests, r.Dispatchable))
		lines = append(lines, strings.Join([]string{r.TaskID, r.Reason, r.QuestionID, r.Question, r.Verdict}, " "))
		if r.Recommendation != "" && m.height >= 20 {
			lines = append(lines, "Advisory: "+r.Recommendation)
		}
	}
	for i := range lines {
		lines[i] = ansi.Truncate(manager.Brief(lines[i], 400), max(1, width), "…")
	}
	return lines
}

func managerWorkerName(row manager.WorkerView) string {
	if row.Name != "" {
		return row.Name
	}
	return row.ID
}

func managerWorkerState(row manager.WorkerView) string {
	state := string(row.Status)
	switch {
	case row.ReadOnly:
		state += "/read-only"
	case !row.Dispatchable:
		state += "/unavailable"
	default:
		state += "/managed"
	}
	if row.TaskStatus != "" {
		state += " · " + string(row.TaskStatus)
	}
	return state
}

func managerCompactWorkerLine(row manager.WorkerView) string {
	progress := []string{row.Step, row.LastTool}
	if row.Files > 0 {
		progress = append(progress, fmt.Sprintf("%d files", row.Files))
	}
	if row.Tokens > 0 {
		progress = append(progress, fmt.Sprintf("%d tokens", row.Tokens))
	}
	return fmt.Sprintf("> %s  %s  %s  %s · dispatchable=%t", managerWorkerName(row), managerWorkerState(row), row.Goal, strings.Join(progress, " · "), row.Dispatchable)
}
