//go:build unix

package proc

import (
	"os"
	"syscall"
)

// Rename re-executes the current binary with argv[0]=role, so process listings
// that read p_comm (notably macOS Activity Monitor and ps) show the role
// instead of "golder". The PID, file descriptors, environment and working
// directory are preserved by execve.
//
// It is best-effort: if the executable cannot be resolved or exec fails, the
// process keeps running under its old name. GOLDER_NO_PROCESS_RENAME disables
// the re-exec for debugging and tests. Calling it more than once is harmless;
// a process already named role returns immediately.
func Rename(role string) {
	if role == "" || os.Getenv("GOLDER_NO_PROCESS_RENAME") != "" {
		return
	}
	if len(os.Args) > 0 && os.Args[0] == role {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	_ = syscall.Exec(exe, renameArgs(role, os.Args), os.Environ())
}

// renameArgs builds the argv for the re-exec: the role replaces argv[0] and
// every original argument is preserved for the child's flag parser.
func renameArgs(role string, args []string) []string {
	argv := make([]string, 1, len(args))
	argv[0] = role
	if len(args) > 1 {
		argv = append(argv, args[1:]...)
	}
	return argv
}
