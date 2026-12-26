package mygoui

import (
	"strings"

	"github.com/getan/golder/gui/appsession"
)

// noteTitleAction retains the tools used by this conversation, even after the
// associated panel is hidden. Snapshots rebuild this state on session changes.
func (a *App) noteTitleAction(item appsession.Item) {
	if item.Kind != appsession.ItemTool || item.Tool == nil {
		return
	}
	name := strings.ToLower(item.Tool.Name)
	var action string
	switch name {
	case "read", "find", "grep", "apply_patch", "workspace":
		action = "files"
	case "browser":
		action = "browser"
	case "computer", "computer_request":
		action = "computer"
	case "terminal", "gui_terminal":
		action = "terminal"
	case "bash":
		command, _ := item.Tool.Input["command"].(string)
		for _, word := range strings.Fields(command) {
			if word == "git" || strings.HasSuffix(word, "/git") {
				action = "changes"
				break
			}
		}
	}
	if action != "" {
		if a.titleActionsUsed == nil {
			a.titleActionsUsed = make(map[string]bool)
		}
		a.titleActionsUsed[action] = true
	}
}
