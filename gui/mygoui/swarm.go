package mygoui

import (
	"context"
	"strings"
	"time"

	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/internal/manager"
)

// The bee is deliberately monochrome and has the same hit box as the hand.
func (a *App) swarmButton(c *ui.Context) ui.Element {
	t := c.Theme()
	action := swarmToggleAction(a.status.SwarmEnabled, a.swarmPanelOpen)
	label, color := "Show Swarm panel", t.Text
	switch action {
	case swarmEnable:
		label, color = "Enable Swarm", t.TextMuted
	case swarmDisable:
		label = "Disable Swarm"
	default:
		if !a.status.SwarmEnabled {
			label, color = "Enable Swarm", t.TextMuted
		}
	}
	if a.status.SwarmEnabled {
		color = t.Text
	}
	button := ui.ButtonBase(c.Key("swarm-mode")).Size(30, 30).Radius(7).
		Background(t.Surface).TextColor(color).Label(label).Tooltip(label).
		Disabled(a.swarmBusy || a.status.ReadOnly || (a.status.Running && action != swarmShowPanel))
	if button.Pressed() {
		button.Background(t.SurfacePressed)
	} else if button.Hovered() || button.FocusVisible() {
		button.Background(t.SurfaceHover)
	}
	button.Children(func() { ui.Icon(c, swarmBeeIcon).Size(16, 16) })
	return button
}

func (a *App) toggleSwarm() {
	if a.swarmBusy || a.status.ReadOnly {
		return
	}
	action := swarmToggleAction(a.status.SwarmEnabled, a.swarmPanelOpen)
	if action == swarmShowPanel {
		a.swarmPanelOpen = true
		if a.swarmPollCancel == nil {
			a.startSwarmPolling()
		}
		a.focusComposer = true
		return
	}
	if a.ctrl == nil || a.status.Running {
		return
	}
	ctrl, win, session := a.ctrl, a.win, a.status.SessionID
	enabled := action == swarmEnable
	a.swarmBusy = true
	go func() {
		err := ctrl.SetSwarmEnabled(enabled)
		if win == nil {
			a.swarmBusy = false
			return
		}
		win.Update(func() {
			if a.ctrl != ctrl || a.status.SessionID != session {
				return
			}
			a.swarmBusy = false
			if err != nil {
				a.banner, a.bannerErr = "Swarm: "+err.Error(), true
				return
			}
			a.status = ctrl.StatusSnapshot()
			if enabled {
				a.swarmPanelOpen = true
				a.startSwarmPolling()
			} else {
				a.resetSwarmPanel()
			}
			a.focusComposer = true
		})
	}()
}

type swarmBeeAction int

const (
	swarmEnable swarmBeeAction = iota
	swarmShowPanel
	swarmDisable
)

func swarmToggleAction(enabled, panelOpen bool) swarmBeeAction {
	if !enabled {
		return swarmEnable
	}
	if panelOpen {
		return swarmDisable
	}
	return swarmShowPanel
}

func (a *App) startSwarmPolling() {
	if a.swarmPollCancel != nil {
		a.swarmPollCancel()
	}
	if a.ctrl == nil || a.win == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.swarmPollCancel = cancel
	a.swarmPollSeq++
	seq, ctrl, win, session := a.swarmPollSeq, a.ctrl, a.win, a.status.SessionID
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			view, err := ctrl.SwarmView(ctx)
			if ctx.Err() != nil {
				return
			}
			win.Update(func() {
				if a.swarmPollSeq != seq || a.ctrl != ctrl || a.status.SessionID != session {
					return
				}
				if err == nil {
					a.swarmView = view
					a.deliverSwarmWake()
				} else {
					a.banner, a.bannerErr = "Swarm refresh: "+err.Error(), true
				}
			})
			select {
			case <-ctx.Done():
				return
			case <-ctrl.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (a *App) deliverSwarmWake() {
	if a.ctrl == nil || a.win == nil || a.swarmWakeBusy || !a.status.SwarmEnabled || a.status.Running || strings.TrimSpace(a.draft) != "" || len(a.attachments) != 0 || len(a.status.QueuedMessages) != 0 {
		return
	}
	ctrl, win, session := a.ctrl, a.win, a.status.SessionID
	task, ok := ctrl.PendingSwarmWake()
	if !ok {
		return
	}
	a.swarmWakeBusy = true
	go func() {
		_ = ctrl.SubmitSwarmWake(context.Background(), session, task)
		win.Update(func() {
			if a.ctrl == ctrl && a.status.SessionID == session {
				a.swarmWakeBusy = false
			}
		})
	}()
}

func (a *App) resetSwarmPanel() {
	if a.swarmPollCancel != nil {
		a.swarmPollCancel()
		a.swarmPollCancel = nil
	}
	a.swarmPollSeq++
	a.swarmView = manager.WorkspaceView{}
	a.swarmPanelOpen, a.swarmBusy, a.swarmWakeBusy = false, false, false
}

// swarmPanel is the compact embedded view: the current goal and a horizontal
// row of worker cards. Detailed transcripts and Board history belong to the
// conversation, not to this strip.
func (a *App) swarmPanel(c *ui.Context) {
	t := c.Theme()
	ui.Column(c.Key("swarm-panel")).Padding(8, 10).Gap(6).Radius(8).Background(t.Surface).Children(func() {
		goal := a.swarmView.PlanStatus.CurrentGoal
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "Goal").FontSize(10.5).FontWeight(600).TextColor(t.TextMuted)
			if goal == "" {
				ui.Text(c, "No active goal").FontSize(11).TextColor(t.TextMuted).Grow(1).SingleLine()
			} else {
				ui.Text(c, manager.Brief(goal, 300)).FontSize(11.5).TextColor(t.Text).Grow(1).SingleLine().Ellipsis("…").Tooltip(goal)
			}
			if subtleButton(c, "×").Label("Hide Swarm panel").Clicked() {
				a.swarmPanelOpen = false
				a.focusComposer = true
			}
		})
		if len(a.swarmView.Workers) == 0 {
			ui.Text(c, "No workers yet. Workers are created only for authorized delegated work.").FontSize(11).TextColor(t.TextMuted).Wrap()
			return
		}
		ui.ScrollHorizontal(c).AlignSelf(ui.Stretch).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Start).Children(func() {
				for _, worker := range a.swarmView.Workers {
					a.swarmWorkerCard(c, worker)
				}
			})
		})
	})
}

func (a *App) swarmWorkerCard(c *ui.Context, worker manager.WorkerView) {
	t := c.Theme()
	label, glyph, color := swarmWorkerBadge(t, worker)
	detail := swarmWorkerDetail(worker)
	snippet := swarmWorkerSnippet(worker.OutputTail)
	ui.Column(c.Key("swarm-worker:"+worker.ID)).Width(232).Shrink(0).Padding(8, 10).Gap(4).Radius(8).
		Background(t.Background).Border(1, t.Border).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
			ui.Text(c, glyph).FontSize(11).TextColor(color)
			ui.Text(c, worker.Name).FontSize(11.5).FontWeight(600).TextColor(t.Text).Grow(1).SingleLine().Ellipsis("…").Tooltip(worker.Name)
			ui.Text(c, label).FontSize(10.5).TextColor(color).SingleLine()
		})
		if detail != "" {
			ui.Text(c, detail).FontSize(10.5).TextColor(t.TextMuted).SingleLine().Ellipsis("…").Tooltip(detail)
		}
		if snippet != "" {
			ui.RichText(c, swarmHighlightSnippet(snippet, t.Dark)...).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).Wrap()
		}
	})
}

func swarmWorkerBadge(t *ui.Theme, worker manager.WorkerView) (label, glyph string, color ui.Color) {
	if worker.Stalled {
		return "stalled", "!", t.Warning
	}
	switch worker.Status {
	case manager.WorkerUnknown:
		return "unknown", "!", t.Warning
	case manager.WorkerStopped, manager.WorkerDestroyed:
		return string(worker.Status), "–", t.TextMuted
	case manager.WorkerFailed:
		return "failed", "✗", t.Danger
	case manager.WorkerStopping:
		return "stopping", "●", t.Warning
	}
	if worker.TaskStatus != "" {
		switch worker.TaskStatus {
		case manager.TaskDispatching, manager.TaskRunning:
			return swarmTaskLabel(worker.TaskStatus), "●", t.Accent
		case manager.TaskDone:
			return "done", "✓", t.Success
		case manager.TaskReview, manager.TaskBlocked, manager.TaskChangesRequested:
			return swarmTaskLabel(worker.TaskStatus), "◇", t.Warning
		case manager.TaskFailed:
			return "failed", "✗", t.Danger
		default:
			return swarmTaskLabel(worker.TaskStatus), "○", t.TextMuted
		}
	}
	switch worker.Status {
	case manager.WorkerBusy, manager.WorkerStarting:
		return string(worker.Status), "●", t.Accent
	default:
		return string(worker.Status), "○", t.TextMuted
	}
}

func swarmTaskLabel(status manager.TaskStatus) string {
	switch status {
	case manager.TaskDispatching:
		return "dispatching"
	case manager.TaskRunning:
		return "running"
	case manager.TaskReview:
		return "review"
	case manager.TaskBlocked:
		return "blocked"
	case manager.TaskChangesRequested:
		return "changes requested"
	case manager.TaskDone:
		return "done"
	case manager.TaskFailed:
		return "failed"
	case manager.TaskDismissed:
		return "dismissed"
	case manager.TaskQueued:
		return "queued"
	default:
		return string(status)
	}
}

func swarmWorkerDetail(worker manager.WorkerView) string {
	if worker.Stalled && worker.StallReason != "" {
		return manager.Brief(worker.StallReason, 90)
	}
	if worker.TaskStatus == manager.TaskRunning || worker.TaskStatus == manager.TaskDispatching {
		step := worker.Step
		if step == "" && worker.ActiveTool != "" {
			step = "Running " + worker.ActiveTool
		}
		if step != "" {
			if worker.ToolElapsed >= time.Second {
				step += " · " + worker.ToolElapsed.Truncate(time.Second).String()
			}
			return manager.Brief(step, 90)
		}
	}
	if worker.ProviderState == manager.ProviderNotReady {
		if worker.ProviderIssue != "" {
			return manager.Brief(worker.ProviderIssue, 90)
		}
		return "provider not ready"
	}
	if reason := strings.TrimSpace(worker.Reason); reason != "" {
		return manager.Brief(reason, 90)
	}
	if reason := strings.TrimSpace(worker.WorkerReason); reason != "" {
		return manager.Brief(reason, 90)
	}
	if worker.LastError != "" {
		return manager.Brief(worker.LastError, 90)
	}
	return ""
}

func swarmWorkerSnippet(output string) string {
	output = strings.TrimSpace(manager.BriefMultiline(output, 1200))
	if output == "" {
		return ""
	}
	lines := strings.Split(output, "\n")
	if len(lines) > 4 {
		lines = lines[len(lines)-4:]
	}
	for i, line := range lines {
		line = strings.TrimRight(line, " \t")
		runes := []rune(line)
		if len(runes) > 72 {
			line = string(runes[:72]) + "…"
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

func swarmHighlightSnippet(text string, dark bool) []ui.Span {
	if text == "" {
		return nil
	}
	if lexer := lexers.Analyse(text); lexer != nil {
		return syntaxTokens(lexer.Config().Name, text, dark)
	}
	return []ui.Span{{Text: text}}
}
