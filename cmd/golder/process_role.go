package main

import (
	"strings"

	"github.com/getan/golder/internal/proc"
)

// processRole returns the display role for one of the hidden long-running
// modes named directly on the command line. It runs before flag parsing and
// config loading, so a re-exec only repeats the cheap start-up work.
//
// Only the first argument is inspected: the hidden modes are launched with
// their flag first, and a later token is far more likely to be a prompt or a
// value than the mode selector. A "--" terminator is not a role.
func processRole(args []string) string {
	if len(args) == 0 {
		return ""
	}
	arg := args[0]
	if arg == "--" || arg == "" || arg[0] != '-' {
		return ""
	}
	name := strings.TrimLeft(arg, "-")
	name, _, _ = strings.Cut(name, "=")
	switch name {
	case "subagent-rpc":
		return proc.RoleSubagent
	case "dream":
		return proc.RoleDream
	case "github-review":
		return proc.RoleReview
	}
	return ""
}
