//go:build linux

package resourceguard

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func systemSignalReady() error {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return fmt.Errorf("resourceguard: stable process handle unavailable: %w", err)
	}
	return unix.Close(fd)
}

func signalIdentity(id Identity, force bool) error {
	// A pidfd is a kernel reference to exactly one process. Opening it before
	// checking /proc prevents a later PID reuse from redirecting the signal.
	fd, err := unix.PidfdOpen(id.PID, 0)
	if err != nil {
		return fmt.Errorf("resourceguard: stable process handle unavailable: %w", err)
	}
	defer unix.Close(fd)
	p, _, err := linuxProcess(id.PID)
	if err != nil || p.Identity != id {
		return fmt.Errorf("resourceguard: process identity changed")
	}
	signal := unix.SIGTERM
	if force {
		signal = unix.SIGKILL
	}
	return unix.PidfdSendSignal(fd, signal, nil, 0)
}
