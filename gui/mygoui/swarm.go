package mygoui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/internal/manager"
)

// The bee is deliberately monochrome and has the same hit box as the hand.
func (a *App) swarmButton(c *ui.Context) ui.Element {
	t := c.Theme()
	label := "Enable Swarm"
	color := t.TextMuted
	if a.status.SwarmEnabled {
		label = "Disable Swarm"
		color = t.Text
	}
	button := ui.ButtonBase(c.Key("swarm-mode")).Size(30, 30).Radius(7).
		Background(t.Surface).TextColor(color).Label(label).Tooltip(label).
		Disabled(a.swarmBusy || a.status.ReadOnly || a.status.Running)
	if button.Pressed() {
		button.Background(t.SurfacePressed)
	} else if button.Hovered() || button.FocusVisible() {
		button.Background(t.SurfaceHover)
	}
	button.Children(func() { ui.Icon(c, swarmBeeIcon).Size(16, 16) })
	return button
}

func (a *App) toggleSwarm() {
	if a.ctrl == nil || a.swarmBusy || a.status.Running || a.status.ReadOnly {
		return
	}
	ctrl, win, session := a.ctrl, a.win, a.status.SessionID
	enabled := !a.status.SwarmEnabled
	a.swarmBusy = true
	go func() {
		err := ctrl.SetSwarmEnabled(enabled)
		if win == nil {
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
			a.swarmPanelOpen = true
			a.startSwarmPolling()
		})
	}()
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

func (a *App) swarmPanel(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Padding(6, 10).Gap(3).Radius(8).Background(t.Surface).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			state := "off"
			if a.status.SwarmEnabled {
				state = "on"
			}
			ui.Text(c, fmt.Sprintf("Swarm · %s · %d workers", state, len(a.swarmView.Workers))).FontSize(11).TextColor(t.Text).Grow(1)
			if subtleButton(c, "×").Label("Hide Swarm panel").Clicked() {
				a.swarmPanelOpen = false
			}
		})
		ui.Scroll(c).MaxHeight(180).Children(func() {
			ui.Column(c).Gap(3).Children(func() {
				if goal := a.swarmView.PlanStatus.CurrentGoal; goal != "" {
					ui.Text(c, "Goal · "+manager.Brief(goal, 300)).FontSize(11).TextColor(t.Text).Wrap()
				}
				if len(a.swarmView.Workers) == 0 {
					ui.Text(c, "No workers yet. Workers are created only for authorized delegated work.").FontSize(11).TextColor(t.TextMuted).Wrap()
				}
				for _, worker := range a.swarmView.Workers {
					label := fmt.Sprintf("%s · %s", worker.Name, worker.Status)
					if worker.WorkerReason != "" {
						label += " (" + worker.WorkerReason + ")"
					}
					if worker.Step != "" {
						label += " · " + manager.Brief(worker.Step, 100)
					}
					ui.Text(c, label).FontSize(11).TextColor(t.Text).Wrap()
					if worker.OutputTail != "" {
						ui.Text(c, manager.BriefMultiline(worker.OutputTail, 600)).FontSize(10).TextColor(t.TextMuted).Wrap()
					}
				}
				if len(a.swarmView.Board) > 0 {
					ui.Text(c, "Board").FontSize(11).TextColor(t.Text)
					start := max(0, len(a.swarmView.Board)-5)
					for _, post := range a.swarmView.Board[start:] {
						ui.Text(c, manager.BoardPostLine(post, 300)).FontSize(10).TextColor(t.TextMuted).Wrap()
					}
				}
			})
		})
	})
}
