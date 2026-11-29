package mygoui

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/hostdeps"
)

// reloadDeps resolves the external programs the app relies on. It uses the same
// lookups the features use, so the report cannot disagree with what actually
// runs: the bundled ripgrep counts, and a PowerShell-only Windows reports no
// Git Bash rather than claiming one.
func (a *App) reloadDeps() {
	paths := hostdeps.Paths{Ripgrep: agenttool.RipgrepPath()}
	if path, err := exec.LookPath("git"); err == nil {
		paths.Git = path
	}
	if runtime.GOOS == "windows" {
		if argv := agenttool.UserTerminalShell(runtime.GOOS, exec.LookPath); len(argv) > 0 {
			if strings.Contains(strings.ToLower(filepath.Base(argv[0])), "bash") {
				paths.Bash = argv[0]
			}
		}
	}
	if runtime.GOOS == "linux" {
		if path, err := exec.LookPath("bwrap"); err == nil {
			paths.Bubblewrap = path
		}
	}
	a.deps = hostdeps.Report(runtime.GOOS, paths)
	a.depsAt = time.Now()
}

// dependencySettingsView is the operator-facing check: what golder needs, what
// this machine has, and the exact command that installs what it does not.
func (a *App) dependencySettingsView(c *ui.Context) {
	t := c.Theme()
	if len(a.deps) == 0 || time.Since(a.depsAt) > 30*time.Second {
		a.reloadDeps()
	}
	ui.Column(c).Gap(8).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "Dependencies").FontSize(13).FontWeight(600)
			ui.Spacer(c)
			if subtleButton(c, "Check again", false).Clicked() {
				a.reloadDeps()
			}
		})
		for _, dep := range a.deps {
			dep := dep
			ui.Row(c).Padding(4, 0).Gap(8).AlignItems(ui.Center).Children(func() {
				state, color := "missing", t.Danger
				if dep.Found {
					state, color = "found", t.Success
				}
				ui.Text(c, "●").FontSize(10).TextColor(color)
				ui.Text(c, dep.Name).FontSize(12).Width(90)
				ui.Text(c, state).FontSize(11).TextColor(color).Width(60)
				detail := dep.Path
				if !dep.Found {
					detail = dep.Hint
				}
				ui.Text(c, detail).FontSize(11).TextColor(t.TextMuted).SingleLine().Ellipsis("…").Grow(1).Tooltip(detail)
			})
		}
		ui.Text(c, "Dependencies are checked with the same lookup the features use; a missing one degrades that feature, never the app.").
			FontSize(11).TextColor(t.TextMuted).MaxWidth(620)
	})
}
