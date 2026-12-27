package proc

// Process roles.
//
// golder re-executes its own binary for several long-lived jobs: the workspace
// multiplexer, the browser hub and its pane, managers and their workers, a
// process-isolated sub-agent, the dream pass, the GitHub review listener, and
// the computer pane. Without a name they all show up as "golder" in Activity
// Monitor, which makes it impossible to tell the browser hub from the agent.
//
// Each role entry point calls Rename before doing any work. On macOS the
// process's p_comm — what Activity Monitor's "Process Name" column and
// `ps -o comm` show — follows argv[0], so replacing the image with
// argv[0]="golder-browse" is enough. The names are kept within macOS's
// 15-byte p_comm limit; role_test.go enforces that.
const (
	// RoleWorkspace is the terminal workspace daemon/client (`golder workspace`).
	RoleWorkspace = "golder-ws"
	// RoleBrowserHub is the long-lived browser broker that owns Chrome.
	RoleBrowserHub = "golder-hub"
	// RoleBrowse is one browser pane's process.
	RoleBrowse = "golder-browse"
	// RoleManager is the manager control plane.
	RoleManager = "golder-manager"
	// RoleWorker is a manager worker.
	RoleWorker = "golder-worker"
	// RoleSubagent is a process-isolated sub-agent.
	RoleSubagent = "golder-subagent"
	// RoleDream is the memory-consolidation subprocess.
	RoleDream = "golder-dream"
	// RoleReview is the GitHub review webhook listener.
	RoleReview = "golder-review"
	// RoleComputer is the computer-use operator pane.
	RoleComputer = "golder-computer"
	// RoleGuardian supervises managed local resource consumption.
	RoleGuardian = "golder-guard"
)
