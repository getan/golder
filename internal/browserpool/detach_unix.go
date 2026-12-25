//go:build darwin || linux

package browserpool

import (
	"os/exec"
	"syscall"

	"github.com/getan/golder/internal/proc"
)

func detach(cmd *exec.Cmd) {
	// Keep Cmd.Path intact but supply the final role at exec time. This avoids
	// proc.Rename re-executing the entire CLI during cold browser startup.
	cmd.Args[0] = proc.RoleBrowserHub
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
