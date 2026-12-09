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

// containedProjectSearch combines the shared local risk table with a narrower
// execution contract. The table alone cannot prove what options or implicit
// inputs touch (e.g. awk executes code); unknown forms still reach review.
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
		class, _, known := classifyCommand(c)
		if !known || class != ReadOnly {
			return false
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
		case "rg", "grep":
			args := c.Argv[1:]
			for len(args) > 0 && strings.HasPrefix(args[0].Text, "-") {
				switch args[0].Text {
				case "-n", "--line-number", "-i", "--ignore-case", "-F", "--fixed-strings", "-w", "--word-regexp", "-E", "--extended-regexp":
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
		case "cat", "ls", "wc", "tail":
			if !containedFileReader(c, root) {
				return false
			}
			searches++
		case "head":
			if i > 0 && p.Commands[i-1].InPipeline && !c.InPipeline && len(c.Argv) == 2 && headCount.MatchString(c.Argv[1].Text) {
				continue
			}
			if !containedFileReader(c, root) {
				return false
			}
			searches++
		default:
			return false
		}
	}
	return searches > 0
}

// containedFileReader admits a small set of arguments whose operands are all
// file paths; unlike the classification table it never assumes unknown flags
// are harmless. Require at least one explicit in-project path.
func containedFileReader(c shellfacts.Command, root string) bool {
	files := 0
	for _, arg := range c.Argv[1:] {
		if strings.HasPrefix(arg.Text, "-") {
			switch c.Argv[0].Text {
			case "ls":
				if arg.Text == "-l" || arg.Text == "-a" || arg.Text == "-la" || arg.Text == "-al" {
					continue
				}
			case "wc":
				if arg.Text == "-l" || arg.Text == "-w" || arg.Text == "-c" {
					continue
				}
			case "head", "tail":
				if headCount.MatchString(arg.Text) {
					continue
				}
			}
			return false
		}
		path := arg.Text
		if path == "" {
			return false
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		if !permissions.InsideResolved(root, path) {
			return false
		}
		files++
	}
	return files > 0
}
