package mygoui

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/manager"
)

type managerDashboard struct {
	open, loading bool
	selected      string
	view          manager.WorkspaceView
	err           string
}

func (a *App) refreshManagerDashboard() {
	d := &a.managerDashboard
	if d.loading || a.win == nil {
		return
	}
	d.loading = true
	win, root := a.win, golderhome.File("manager")
	go func() {
		view, err := manager.ReadView(root, time.Now())
		win.Update(func() {
			d.loading = false
			if err != nil {
				d.err = err.Error()
				return
			}
			d.err, d.view = "", view
		})
	}()
}

func (a *App) managerDashboardModal(c *ui.Context) {
	d := &a.managerDashboard
	if !d.open {
		return
	}
	t := c.Theme()
	ui.Modal(c, &d.open, func() {
		ui.Column(c).Width(600).Padding(18).Gap(10).Children(func() {
			ui.Text(c, "Workspace Manager").FontSize(16).Bold()
			ui.Text(c, fmt.Sprintf("%d workers · %d tasks need attention · read-only snapshot", len(d.view.Workers), len(d.view.Attention))).TextColor(t.TextMuted).Wrap()
			if d.err != "" {
				ui.Text(c, d.err).TextColor(t.Warning).Wrap()
			}
			ui.Scroll(c).MaxHeight(460).Children(func() {
				ui.Column(c).Gap(6).Children(func() {
					for _, row := range d.view.Workers {
						name := row.Name
						if name == "" {
							name = row.ID
						}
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
						if subtleButton(c.Key(row.ID), name+" · "+state).Clicked() {
							if d.selected == row.ID {
								d.selected = ""
							} else {
								d.selected = row.ID
							}
						}
						if d.selected == row.ID {
							ui.Text(c, row.Project).Wrap()
							ui.Text(c, row.Goal).Wrap()
							ui.Text(c, fmt.Sprintf("%s · %s · %d files · %d tokens · dispatchable=%t", row.Step, row.LastTool, row.Files, row.Tokens, row.Dispatchable)).Wrap()
							ui.Text(c, row.Tests+" "+row.Reason+" "+row.QuestionID+" "+row.Question+" "+row.Verdict).Wrap()
							if row.Recommendation != "" {
								ui.Text(c, "Advisory: "+row.Recommendation).Wrap()
							}
						}
					}
				})
			})
			ui.Row(c).Gap(8).Children(func() {
				if subtleButton(c, "Refresh", d.loading).Clicked() {
					a.refreshManagerDashboard()
				}
				if subtleButton(c, "Close").Clicked() {
					d.open = false
				}
			})
		})
	})
}
