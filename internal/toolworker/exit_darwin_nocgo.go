//go:build darwin && !cgo

package toolworker

import (
	"os"
	"syscall"
)

func exitToolWorker(code int) {
	_, _, _ = syscall.RawSyscall(syscall.SYS_EXIT, uintptr(code), 0, 0)
	os.Exit(code)
}
