package tui

import (
	"context"
	"fmt"

	tea "charm.land/bubbletea/v2"
	"github.com/getan/golder/internal/extensions"
)

type marketOperationMsg struct {
	action string
	id     string
	err    error
}

func (m Model) beginMarketOperation(id, action string) (tea.Model, tea.Cmd) {
	if m.marketBusy || m.opts.Extensions == nil {
		return m, nil
	}
	if id == "lark" {
		return m.beginLarkWizard()
	}
	market, err := extensions.NewMarketService(m.opts.Extensions)
	if err != nil {
		m.transcript.addSystem("Plugin market unavailable: " + err.Error())
		return m, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.marketBusy = true
	m.marketCancel = cancel
	m.menu.close()
	m.relayout()
	return m, func() tea.Msg {
		var opErr error
		progress := func(p extensions.MarketProgress) {
			// Progress is intentionally kept inside the operation. The final result
			// is the only tea message so a slow download cannot flood the TUI loop.
			_ = p
		}
		switch action {
		case "install":
			opErr = market.InstallAndEnable(ctx, id, extensions.MarketInstallOptions{}, progress)
		case "update":
			opErr = market.UpdateAndEnable(ctx, id, progress)
		case "uninstall":
			opErr = market.Uninstall(ctx, id, extensions.MarketUninstallOptions{}, progress)
		default:
			opErr = fmt.Errorf("unknown market action %q", action)
		}
		return marketOperationMsg{action: action, id: id, err: opErr}
	}
}

func (m Model) finishMarketOperation(msg marketOperationMsg) (tea.Model, tea.Cmd) {
	if m.marketCancel != nil {
		m.marketCancel()
	}
	m.marketCancel = nil
	m.marketBusy = false
	if msg.err != nil {
		m.transcript.addSystem(fmt.Sprintf("Plugin %s %s failed: %v", msg.id, msg.action, msg.err))
	} else {
		m.transcript.addSystem(fmt.Sprintf("Plugin %s %s completed.", msg.id, msg.action))
	}
	m.relayout()
	return m.openExtensions("extensions")
}
