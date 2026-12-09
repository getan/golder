package judge

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/shellfacts"
)

var headCount = regexp.MustCompile(`^-[0-9]+$`)

// A prior sandbox failure can be the reason this escape was requested. Do not
// silently rerun contained in that case: leave the capability to the reviewer.
func priorSandboxFailure(ctx context.Context) bool {
	for _, msg := range agentcore.MessageSnapshotFromContext(ctx) {
		if r, ok := msg.(agentcore.ToolResultMessage); ok && r.ToolName == "bash" && r.IsError && LooksSandboxDenied(agentcore.ContentToText(r.Content)) {
			return true
		}
	}
	return false
}

// containedProjectSearch recognizes only literal rg searches optionally piped
// through head, with an optional cd to the actual working directory. This is
// deliberately narrower than the risk table: parsing an arbitrary command as
// read-only does not prove what its flags, cwd, or implicit inputs will touch.
func containedProjectSearch(call agentcore.AgentToolCall, root string) bool {
	if !strings.EqualFold(call.Name, "bash") || !escalationRequested(call.Arguments) || root == "" {
		return false
	}
	var a struct {
		Command string `json:"command"`
		Network string `json:"network"`
		Profile string `json:"profile"`
	}
	if json.Unmarshal(call.Arguments, &a) != nil || a.Network != "" && a.Network != "off" || a.Profile != "" {
		return false
	}
	if !filepath.IsAbs(root) {
		return false
	}
	p := shellfacts.Parse(a.Command)
	if ok, _ := p.Enumerable(); !ok || len(p.Commands) == 0 || len(p.Commands) != len(p.AllCommands()) {
		return false
	}
	searches := 0
	for i, c := range p.Commands {
		if len(c.Argv) == 0 || len(c.Assigns) != 0 || len(c.Redirs) != 0 || c.Background || c.Negated {
			return false
		}
		for _, word := range c.Argv {
			if word.Dynamic {
				return false
			}
		}
		switch c.Argv[0].Text {
		case "cd":
			if i != 0 || c.InPipeline || len(c.Argv) != 2 {
				return false
			}
			p := c.Argv[1].Text
			if !filepath.IsAbs(p) {
				p = filepath.Join(root, p)
			}
			if permissions.Canonical(p) != permissions.Canonical(root) {
				return false
			}
		case "rg":
			args := c.Argv[1:]
			for len(args) > 0 && strings.HasPrefix(args[0].Text, "-") {
				switch args[0].Text {
				case "-n", "--line-number", "-i", "--ignore-case", "-F", "--fixed-strings", "-w", "--word-regexp":
				default:
					return false
				}
				args = args[1:]
			}
			if len(args) < 2 || strings.HasPrefix(args[0].Text, "-") {
				return false
			}
			for _, arg := range args[1:] {
				if arg.Text == "" || strings.HasPrefix(arg.Text, "-") || !permissions.InsideResolved(root, filepath.Join(root, arg.Text)) {
					return false
				}
				if filepath.IsAbs(arg.Text) && !permissions.InsideResolved(root, arg.Text) {
					return false
				}
			}
			searches++
		case "head":
			if i == 0 || !p.Commands[i-1].InPipeline || p.Commands[i-1].Argv[0].Text != "rg" || c.InPipeline || len(c.Argv) != 2 || !headCount.MatchString(c.Argv[1].Text) {
				return false
			}
		default:
			return false
		}
	}
	return searches > 0
}
