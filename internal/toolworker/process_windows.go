//go:build windows

package toolworker

import "os/exec"

func configureWorkerProcess(*exec.Cmd) {}

func killWorkerProcess(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
