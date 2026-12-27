//go:build windows

package resourceguard

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func systemSignalReady() error { return nil }

func signalIdentity(id Identity, _ bool) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(id.PID))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil || created.Nanoseconds()/1_000_000 <= 0 || uint64(created.Nanoseconds()/1_000_000) != id.Start {
		return fmt.Errorf("resourceguard: process identity changed")
	}
	// Windows has no generic SIGTERM for an arbitrary process. A job-object
	// adapter can provide a graceful phase; this per-process fallback is a kill.
	return windows.TerminateProcess(h, 1)
}
